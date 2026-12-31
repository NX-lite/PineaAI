package bthid

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
)

const (
	bluezBusName      = "org.bluez"
	systemBusSockPath = "/run/dbus/system_bus_socket"
	adapterPath       = "/org/bluez/hci0"
	appRootPath       = dbus.ObjectPath("/com/pineacam/hogp")
	advObjectPath     = dbus.ObjectPath("/com/pineacam/hogp/adv")

	gattManagerIface     = "org.bluez.GattManager1"
	leAdvManagerIface    = "org.bluez.LEAdvertisingManager1"
	gattServiceIface     = "org.bluez.GattService1"
	gattCharIface        = "org.bluez.GattCharacteristic1"
	gattDescIface        = "org.bluez.GattDescriptor1"
	leAdvIface           = "org.bluez.LEAdvertisement1"
	adapterIface         = "org.bluez.Adapter1"
	deviceIface          = "org.bluez.Device1"
	objectManagerIface   = "org.freedesktop.DBus.ObjectManager"
	propertiesIface      = "org.freedesktop.DBus.Properties"
	reportRefDescUUID    = "00002908-0000-1000-8000-00805f9b34fb"
	hidServicePath       = dbus.ObjectPath("/com/pineacam/hogp/service0")
	hidInfoCharPath      = dbus.ObjectPath("/com/pineacam/hogp/service0/char0")
	hidReportMapCharPath = dbus.ObjectPath("/com/pineacam/hogp/service0/char1")
	hidCtrlPtCharPath    = dbus.ObjectPath("/com/pineacam/hogp/service0/char2")
	hidProtoModeCharPath = dbus.ObjectPath("/com/pineacam/hogp/service0/char3")
	hidKbdReportCharPath = dbus.ObjectPath("/com/pineacam/hogp/service0/char4")
	hidKbdReportDescPath = dbus.ObjectPath("/com/pineacam/hogp/service0/char4/desc0")
	hidMouseCharPath     = dbus.ObjectPath("/com/pineacam/hogp/service0/char5")
	hidMouseDescPath     = dbus.ObjectPath("/com/pineacam/hogp/service0/char5/desc0")
	disServicePath       = dbus.ObjectPath("/com/pineacam/hogp/service1")
	disPnPIDCharPath     = dbus.ObjectPath("/com/pineacam/hogp/service1/char0")
	basServicePath       = dbus.ObjectPath("/com/pineacam/hogp/service2")
	basLevelCharPath     = dbus.ObjectPath("/com/pineacam/hogp/service2/char0")

	maxDragSteps = 200
)

var (
	ErrEStopActive   = errors.New("estop is active")
	ErrInvalidAction = errors.New("invalid hid action")
)

var (
	// Combined Keyboard (Report ID 1) + Absolute/Relative Mouse (Report ID 2) HID descriptor.
	hidReportMap = []byte{
		// Keyboard (Report ID 1)
		0x05, 0x01, // Usage Page (Generic Desktop)
		0x09, 0x06, // Usage (Keyboard)
		0xA1, 0x01, // Collection (Application)
		0x85, 0x01, //   Report ID (1)
		0x05, 0x07, //   Usage Page (Key Codes)
		0x19, 0xE0, //   Usage Minimum (224)
		0x29, 0xE7, //   Usage Maximum (231)
		0x15, 0x00, //   Logical Minimum (0)
		0x25, 0x01, //   Logical Maximum (1)
		0x75, 0x01, //   Report Size (1)
		0x95, 0x08, //   Report Count (8)
		0x81, 0x02, //   Input (Data, Variable, Absolute)
		0x95, 0x01, //   Report Count (1)
		0x75, 0x08, //   Report Size (8)
		0x81, 0x01, //   Input (Constant)
		0x95, 0x06, //   Report Count (6)
		0x75, 0x08, //   Report Size (8)
		0x15, 0x00, //   Logical Minimum (0)
		0x25, 0x65, //   Logical Maximum (101)
		0x05, 0x07, //   Usage Page (Key Codes)
		0x19, 0x00, //   Usage Minimum (0)
		0x29, 0x65, //   Usage Maximum (101)
		0x81, 0x00, //   Input (Data, Array)
		0xC0, // End Collection

		// Absolute Touchpad/Mouse (Report ID 2)
		0x05, 0x01, // Usage Page (Generic Desktop)
		0x09, 0x02, // Usage (Mouse)
		0xA1, 0x01, // Collection (Application)
		0x85, 0x02, //   Report ID (2)
		0x09, 0x01, //   Usage (Pointer)
		0xA1, 0x00, //   Collection (Physical)
		0x05, 0x09, //     Usage Page (Buttons)
		0x19, 0x01, //     Usage Minimum (1)
		0x29, 0x03, //     Usage Maximum (3)
		0x15, 0x00, //     Logical Minimum (0)
		0x25, 0x01, //     Logical Maximum (1)
		0x95, 0x03, //     Report Count (3)
		0x75, 0x01, //     Report Size (1)
		0x81, 0x02, //     Input (Data, Variable, Absolute)
		0x95, 0x01, //     Report Count (1)
		0x75, 0x05, //     Report Size (5)
		0x81, 0x01, //     Input (Constant)
		0x05, 0x01, //     Usage Page (Generic Desktop)
		0x09, 0x30, //     Usage (X)
		0x09, 0x31, //     Usage (Y)
		0x15, 0x00, //     Logical Minimum (0)
		0x26, 0xFF, 0x7F, // Logical Maximum (32767)
		0x75, 0x10, //     Report Size (16)
		0x95, 0x02, //     Report Count (2)
		0x81, 0x02, //     Input (Data, Variable, Absolute)
		0x09, 0x38, //     Usage (Wheel)
		0x15, 0x81, //     Logical Minimum (-127)
		0x25, 0x7F, //     Logical Maximum (127)
		0x75, 0x08, //     Report Size (8)
		0x95, 0x01, //     Report Count (1)
		0x81, 0x06, //     Input (Data, Variable, Relative)
		0xC0,       //   End Collection
		0xC0,       // End Collection
	}
)

type Status struct {
	Available bool   `json:"available"`
	Paired    bool   `json:"paired"`
	Reason    string `json:"reason"`
}

type HIDAction struct {
	Action string   `json:"action"`
	X      float64  `json:"x"`
	Y      float64  `json:"y"`
	DX     float64  `json:"dx"`
	DY     float64  `json:"dy"`
	X1     float64  `json:"x1"`
	Y1     float64  `json:"y1"`
	X2     float64  `json:"x2"`
	Y2     float64  `json:"y2"`
	Button string   `json:"button"`
	Down   bool     `json:"down"`
	Steps  int      `json:"steps"`
	Text   string   `json:"text"`
	Keys   []string `json:"keys"`
}

type deviceState struct {
	paired       bool
	connected    bool
	hasConnected bool
}

type Manager struct {
	mu        sync.RWMutex
	conn      *dbus.Conn
	available bool
	paired    bool
	reason    string
	devices   map[dbus.ObjectPath]deviceState

	estopMu     sync.RWMutex
	estopActive bool
	estopCh     chan struct{}

	protocolMode byte
	kbdNotifying bool
	mouseNotify  bool
	lastKbd      []byte
	lastMouse    []byte
	lastX         int
	lastY         int
	dragStepDelay time.Duration

	emitFn func(path dbus.ObjectPath, report []byte) error
}

func NewManager() *Manager {
	return &Manager{
		devices:       make(map[dbus.ObjectPath]deviceState),
		estopCh:       make(chan struct{}),
		protocolMode:  1,
		lastKbd:       make([]byte, 8),
		lastMouse:     make([]byte, 6),
		dragStepDelay: 12 * time.Millisecond,
	}
}

func (m *Manager) Status() Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return Status{
		Available: m.available,
		Paired:    m.paired,
		Reason:    m.reason,
	}
}

func (m *Manager) Start(ctx context.Context) {
	if runtime.GOOS != "linux" {
		m.setUnavailable(fmt.Sprintf("bluez hogp requires linux (current os: %s)", runtime.GOOS))
		return
	}
	if _, err := os.Stat(systemBusSockPath); err != nil {
		m.setUnavailable(fmt.Sprintf("system dbus socket unavailable at %s: %v", systemBusSockPath, err))
		return
	}

	conn, err := dbus.Dial("unix:path=" + systemBusSockPath)
	if err != nil {
		m.setUnavailable(fmt.Sprintf("dbus dial failed: %v", err))
		return
	}
	if err := conn.Auth(nil); err != nil {
		conn.Close()
		m.setUnavailable(fmt.Sprintf("dbus auth failed: %v", err))
		return
	}
	if err := conn.Hello(); err != nil {
		conn.Close()
		m.setUnavailable(fmt.Sprintf("dbus hello failed: %v", err))
		return
	}

	if err := m.probeAndRegister(ctx, conn); err != nil {
		conn.Close()
		m.setUnavailable(err.Error())
		return
	}

	m.mu.Lock()
	m.conn = conn
	m.available = true
	m.reason = "bluez hogp registered on hci0"
	m.mu.Unlock()

	go m.watchDevices(ctx, conn)
}

func (m *Manager) setUnavailable(reason string) {
	m.mu.Lock()
	m.available = false
	m.paired = false
	m.reason = reason
	m.mu.Unlock()
}

func (m *Manager) probeAndRegister(ctx context.Context, conn *dbus.Conn) error {
	obj := conn.Object(bluezBusName, "/")
	var managed map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := obj.CallWithContext(ctx, objectManagerIface+".GetManagedObjects", 0).Store(&managed); err != nil {
		return fmt.Errorf("bluez service unavailable: %w", err)
	}

	ifaces, ok := managed[dbus.ObjectPath(adapterPath)]
	if !ok {
		return fmt.Errorf("bluez adapter %s not found", adapterPath)
	}
	if _, ok := ifaces[gattManagerIface]; !ok {
		return fmt.Errorf("bluez adapter %s lacks %s", adapterPath, gattManagerIface)
	}

	// Ensure adapter is powered on, pairable, and discoverable for BLE-HID hosts.
	adapterObj := conn.Object(bluezBusName, dbus.ObjectPath(adapterPath))
	_ = adapterObj.CallWithContext(ctx, propertiesIface+".Set", 0, adapterIface, "Powered", dbus.MakeVariant(true))
	_ = adapterObj.CallWithContext(ctx, propertiesIface+".Set", 0, adapterIface, "PairableTimeout", dbus.MakeVariant(uint32(0)))
	_ = adapterObj.CallWithContext(ctx, propertiesIface+".Set", 0, adapterIface, "Pairable", dbus.MakeVariant(true))
	_ = adapterObj.CallWithContext(ctx, propertiesIface+".Set", 0, adapterIface, "DiscoverableTimeout", dbus.MakeVariant(uint32(0)))
	_ = adapterObj.CallWithContext(ctx, propertiesIface+".Set", 0, adapterIface, "Discoverable", dbus.MakeVariant(true))

	// Populate initial per-device paired/connected state.
	for objPath, devIfaces := range managed {
		if devProps, isDev := devIfaces[deviceIface]; isDev {
			m.applyDeviceProperties(objPath, devProps)
		}
	}

	if err := m.exportDBusObjects(conn); err != nil {
		return fmt.Errorf("export hogp objects: %w", err)
	}

	if err := adapterObj.CallWithContext(ctx, gattManagerIface+".RegisterApplication", 0, appRootPath, map[string]dbus.Variant{}).Err; err != nil {
		return fmt.Errorf("register gatt application: %w", err)
	}

	if _, hasAdv := ifaces[leAdvManagerIface]; hasAdv {
		if err := adapterObj.CallWithContext(ctx, leAdvManagerIface+".RegisterAdvertisement", 0, advObjectPath, map[string]dbus.Variant{}).Err; err != nil {
			return fmt.Errorf("register ble advertisement: %w", err)
		}
	}
	return nil
}

func (m *Manager) buildGATTProfile() ([]*gattService, []*gattCharacteristic, []*gattDescriptor) {
	services := []*gattService{
		{path: hidServicePath, uuid: "1812", primary: true},
		{path: disServicePath, uuid: "180A", primary: true},
		{path: basServicePath, uuid: "180F", primary: true},
	}
	chars := []*gattCharacteristic{
		{mgr: m, path: hidInfoCharPath, service: hidServicePath, uuid: "2A4A", flags: []string{"read"}, value: []byte{0x11, 0x01, 0x00, 0x03}},
		{mgr: m, path: hidReportMapCharPath, service: hidServicePath, uuid: "2A4B", flags: []string{"encrypt-read"}, value: hidReportMap},
		{mgr: m, path: hidCtrlPtCharPath, service: hidServicePath, uuid: "2A4C", flags: []string{"write-without-response"}, kind: "ctrl"},
		{mgr: m, path: hidProtoModeCharPath, service: hidServicePath, uuid: "2A4E", flags: []string{"read", "write-without-response"}, kind: "proto"},
		{mgr: m, path: hidKbdReportCharPath, service: hidServicePath, uuid: "2A4D", flags: []string{"encrypt-read", "encrypt-notify"}, kind: "kbd", hasNotify: true},
		{mgr: m, path: hidMouseCharPath, service: hidServicePath, uuid: "2A4D", flags: []string{"encrypt-read", "encrypt-notify"}, kind: "mouse", hasNotify: true},
		{mgr: m, path: disPnPIDCharPath, service: disServicePath, uuid: "2A50", flags: []string{"read"}, value: []byte{0x02, 0x6B, 0x1D, 0x01, 0x00, 0x01, 0x00}},
		{mgr: m, path: basLevelCharPath, service: basServicePath, uuid: "2A19", flags: []string{"read"}, value: []byte{100}},
	}
	descs := []*gattDescriptor{
		{path: hidKbdReportDescPath, charPath: hidKbdReportCharPath, uuid: reportRefDescUUID, flags: []string{"encrypt-read"}, value: []byte{0x01, 0x01}},
		{path: hidMouseDescPath, charPath: hidMouseCharPath, uuid: reportRefDescUUID, flags: []string{"encrypt-read"}, value: []byte{0x02, 0x01}},
	}
	return services, chars, descs
}

func (m *Manager) exportDBusObjects(conn *dbus.Conn) error {
	om := &objectManager{mgr: m}
	if err := conn.Export(om, appRootPath, objectManagerIface); err != nil {
		return err
	}
	if err := conn.Export(introspect.NewIntrospectable(&introspect.Node{
		Name: string(appRootPath),
		Interfaces: []introspect.Interface{
			introspect.IntrospectData,
			{Name: objectManagerIface},
		},
	}), appRootPath, "org.freedesktop.DBus.Introspectable"); err != nil {
		return err
	}

	services, chars, descs := m.buildGATTProfile()
	for _, svc := range services {
		if err := conn.Export(svc, svc.path, gattServiceIface); err != nil {
			return err
		}
		if err := conn.Export(svc, svc.path, propertiesIface); err != nil {
			return err
		}
	}
	for _, c := range chars {
		if err := conn.Export(c, c.path, gattCharIface); err != nil {
			return err
		}
		if err := conn.Export(c, c.path, propertiesIface); err != nil {
			return err
		}
	}
	for _, d := range descs {
		if err := conn.Export(d, d.path, gattDescIface); err != nil {
			return err
		}
		if err := conn.Export(d, d.path, propertiesIface); err != nil {
			return err
		}
	}

	adv := &leAdvertisement{}
	if err := conn.Export(adv, advObjectPath, leAdvIface); err != nil {
		return err
	}
	if err := conn.Export(adv, advObjectPath, propertiesIface); err != nil {
		return err
	}
	return nil
}

func (m *Manager) applyDeviceProperties(path dbus.ObjectPath, changed map[string]dbus.Variant) {
	if path == "" || len(changed) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	st := m.devices[path]
	updated := false
	if v, ok := changed["Paired"]; ok {
		if b, ok := v.Value().(bool); ok {
			st.paired = b
			updated = true
		}
	}
	if v, ok := changed["Connected"]; ok {
		if b, ok := v.Value().(bool); ok {
			st.connected = b
			st.hasConnected = true
			updated = true
		}
	}
	if !updated {
		return
	}
	if !st.paired && !st.connected {
		delete(m.devices, path)
	} else {
		m.devices[path] = st
	}
	m.recomputePairedLocked()
}

func (m *Manager) removeDevice(path dbus.ObjectPath) {
	if path == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.devices[path]; ok {
		delete(m.devices, path)
		m.recomputePairedLocked()
	}
}

func (m *Manager) recomputePairedLocked() {
	for _, st := range m.devices {
		if st.connected || (!st.hasConnected && st.paired) {
			m.paired = true
			return
		}
	}
	m.paired = false
}

func (m *Manager) watchDevices(ctx context.Context, conn *dbus.Conn) {
	_ = conn.AddMatchSignal(
		dbus.WithMatchInterface(propertiesIface),
		dbus.WithMatchMember("PropertiesChanged"),
		dbus.WithMatchArg(0, deviceIface),
	)
	_ = conn.AddMatchSignal(
		dbus.WithMatchInterface(objectManagerIface),
		dbus.WithMatchMember("InterfacesRemoved"),
	)
	sigCh := make(chan *dbus.Signal, 16)
	conn.Signal(sigCh)

	for {
		select {
		case <-ctx.Done():
			return
		case sig, ok := <-sigCh:
			if !ok {
				return
			}
			switch sig.Name {
			case propertiesIface + ".PropertiesChanged":
				if len(sig.Body) < 2 {
					continue
				}
				changed, ok := sig.Body[1].(map[string]dbus.Variant)
				if !ok {
					continue
				}
				m.applyDeviceProperties(sig.Path, changed)
			case objectManagerIface + ".InterfacesRemoved":
				if len(sig.Body) < 2 {
					continue
				}
				objPath, ok := sig.Body[0].(dbus.ObjectPath)
				if !ok {
					continue
				}
				ifaces, ok := sig.Body[1].([]string)
				if !ok {
					continue
				}
				for _, iface := range ifaces {
					if iface == deviceIface {
						m.removeDevice(objPath)
						break
					}
				}
			}
		}
	}
}

func (m *Manager) Close() {
	m.mu.Lock()
	conn := m.conn
	m.conn = nil
	m.available = false
	m.mu.Unlock()
	if conn != nil {
		adapterObj := conn.Object(bluezBusName, dbus.ObjectPath(adapterPath))
		_ = adapterObj.Call(leAdvManagerIface+".UnregisterAdvertisement", 0, advObjectPath)
		_ = adapterObj.Call(gattManagerIface+".UnregisterApplication", 0, appRootPath)
		conn.Close()
	}
}

func (m *Manager) SetEStop(active bool) {
	m.estopMu.Lock()
	if active {
		if !m.estopActive {
			m.estopActive = true
			close(m.estopCh)
		}
	} else if m.estopActive {
		m.estopActive = false
		m.estopCh = make(chan struct{})
	}
	m.estopMu.Unlock()

	if active {
		m.mu.RLock()
		ready := m.available && (m.conn != nil || m.emitFn != nil)
		m.mu.RUnlock()
		if ready {
			_ = m.releaseAll()
		}
	}
}

func (m *Manager) IsEStop() bool {
	m.estopMu.RLock()
	active := m.estopActive
	m.estopMu.RUnlock()
	return active
}

func (m *Manager) estopSignal() (bool, <-chan struct{}) {
	m.estopMu.RLock()
	active := m.estopActive
	ch := m.estopCh
	m.estopMu.RUnlock()
	return active, ch
}

func (m *Manager) sleepOrCancel(ctx context.Context, d time.Duration) error {
	active, estopCh := m.estopSignal()
	if active {
		return ErrEStopActive
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-estopCh:
		return ErrEStopActive
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (m *Manager) checkCanceled(ctx context.Context) error {
	if active, _ := m.estopSignal(); active {
		return ErrEStopActive
	}
	return ctx.Err()
}

func ValidateAction(act HIDAction) error {
	floats := []struct {
		name string
		val  float64
	}{
		{"x", act.X},
		{"y", act.Y},
		{"dx", act.DX},
		{"dy", act.DY},
		{"x1", act.X1},
		{"y1", act.Y1},
		{"x2", act.X2},
		{"y2", act.Y2},
	}
	for _, f := range floats {
		if math.IsNaN(f.val) || math.IsInf(f.val, 0) {
			return fmt.Errorf("%w: non-finite %s", ErrInvalidAction, f.name)
		}
	}
	switch act.Action {
	case "move_abs", "move_rel", "click", "double_click", "mouse_button", "drag", "scroll", "type", "hotkey", "release_all":
		return nil
	default:
		return fmt.Errorf("%w: unsupported hid action: %s", ErrInvalidAction, act.Action)
	}
}

func (m *Manager) releaseAll() error {
	kbdErr := m.emitKbd(0, 0)
	m.mu.RLock()
	x, y := m.lastX, m.lastY
	m.mu.RUnlock()
	mouseErr := m.emitMouse(x, y, 0, 0)
	if kbdErr != nil {
		return kbdErr
	}
	return mouseErr
}

func (m *Manager) ExecuteAction(ctx context.Context, act HIDAction) error {
	if err := ValidateAction(act); err != nil {
		return err
	}

	m.mu.RLock()
	avail := m.available
	reason := m.reason
	conn := m.conn
	emitFn := m.emitFn
	m.mu.RUnlock()

	if !avail || (conn == nil && emitFn == nil) {
		return fmt.Errorf("bthid unavailable: %s", reason)
	}

	if err := m.checkCanceled(ctx); err != nil {
		_ = m.releaseAll()
		return err
	}

	switch act.Action {
	case "move_abs":
		return m.emitMouse(clampCoord(act.X), clampCoord(act.Y), 0, 0)
	case "move_rel":
		dx := clampFloatToInt(act.DX, -1000, 1000)
		dy := clampFloatToInt(act.DY, -1000, 1000)
		m.mu.RLock()
		x := clampNorm(m.lastX + dx)
		y := clampNorm(m.lastY + dy)
		m.mu.RUnlock()
		return m.emitMouse(x, y, 0, 0)
	case "click":
		x, y := clampCoord(act.X), clampCoord(act.Y)
		btn := buttonMask(act.Button)
		if err := m.emitMouse(x, y, btn, 0); err != nil {
			return err
		}
		if err := m.sleepOrCancel(ctx, 20*time.Millisecond); err != nil {
			_ = m.releaseAll()
			return err
		}
		return m.emitMouse(x, y, 0, 0)
	case "double_click":
		x, y := clampCoord(act.X), clampCoord(act.Y)
		btn := buttonMask(act.Button)
		for i := 0; i < 2; i++ {
			if err := m.checkCanceled(ctx); err != nil {
				_ = m.releaseAll()
				return err
			}
			if err := m.emitMouse(x, y, btn, 0); err != nil {
				return err
			}
			if err := m.sleepOrCancel(ctx, 20*time.Millisecond); err != nil {
				_ = m.releaseAll()
				return err
			}
			if err := m.emitMouse(x, y, 0, 0); err != nil {
				return err
			}
			if i == 0 {
				if err := m.sleepOrCancel(ctx, 40*time.Millisecond); err != nil {
					_ = m.releaseAll()
					return err
				}
			}
		}
		return nil
	case "mouse_button":
		var btn byte
		if act.Down {
			btn = buttonMask(act.Button)
		}
		return m.emitMouse(clampCoord(act.X), clampCoord(act.Y), btn, 0)
	case "drag":
		steps := act.Steps
		if steps <= 0 {
			steps = 10
		} else if steps > maxDragSteps {
			steps = maxDragSteps
		}
		x1, y1 := clampCoord(act.X1), clampCoord(act.Y1)
		x2, y2 := clampCoord(act.X2), clampCoord(act.Y2)
		btn := buttonMask(act.Button)
		for i := 0; i <= steps; i++ {
			if err := m.checkCanceled(ctx); err != nil {
				_ = m.releaseAll()
				return err
			}
			x := x1 + (x2-x1)*i/steps
			y := y1 + (y2-y1)*i/steps
			if err := m.emitMouse(x, y, btn, 0); err != nil {
				return err
			}
			stepDelay := m.dragStepDelay
			if stepDelay <= 0 {
				stepDelay = 12 * time.Millisecond
			}
			if err := m.sleepOrCancel(ctx, stepDelay); err != nil {
				_ = m.releaseAll()
				return err
			}
		}
		return m.emitMouse(x2, y2, 0, 0)
	case "scroll":
		wheel := int8(clampFloatToInt(act.DY, -127, 127))
		return m.emitMouse(clampCoord(act.X), clampCoord(act.Y), 0, wheel)
	case "type":
		for _, r := range act.Text {
			if err := m.checkCanceled(ctx); err != nil {
				_ = m.releaseAll()
				return err
			}
			mod, code, ok := runeToHIDUsage(r)
			if !ok {
				continue
			}
			if err := m.emitKbd(mod, code); err != nil {
				return err
			}
			stepDelay := m.dragStepDelay
			if stepDelay <= 0 {
				stepDelay = 12 * time.Millisecond
			}
			if err := m.sleepOrCancel(ctx, stepDelay); err != nil {
				_ = m.releaseAll()
				return err
			}
			if err := m.emitKbd(0, 0); err != nil {
				return err
			}
		}
		return nil
	case "hotkey":
		mod, codes := EncodeHotkey(act.Keys)
		if err := m.emitKbd(mod, codes...); err != nil {
			return err
		}
		if err := m.sleepOrCancel(ctx, 25*time.Millisecond); err != nil {
			_ = m.releaseAll()
			return err
		}
		return m.emitKbd(0, 0)
	case "release_all":
		return m.releaseAll()
	default:
		return fmt.Errorf("%w: unsupported hid action: %s", ErrInvalidAction, act.Action)
	}
}

func (m *Manager) emitReport(path dbus.ObjectPath, report []byte) error {
	m.mu.RLock()
	emitFn := m.emitFn
	conn := m.conn
	m.mu.RUnlock()

	if emitFn != nil {
		return emitFn(path, report)
	}
	if conn == nil {
		return errors.New("dbus connection closed")
	}
	return conn.Emit(path, propertiesIface+".PropertiesChanged", gattCharIface, map[string]dbus.Variant{
		"Value": dbus.MakeVariant(report),
	}, []string{})
}

func (m *Manager) emitMouse(x, y int, buttons byte, wheel int8) error {
	x = clampNorm(x)
	y = clampNorm(y)
	report := EncodeMouseReport(x, y, buttons, wheel)

	m.mu.Lock()
	m.lastX = x
	m.lastY = y
	m.lastMouse = report
	m.mu.Unlock()

	return m.emitReport(hidMouseCharPath, report)
}

func (m *Manager) emitKbd(mod byte, keys ...byte) error {
	report := EncodeKeyReport(mod, keys...)

	m.mu.Lock()
	m.lastKbd = report
	m.mu.Unlock()

	return m.emitReport(hidKbdReportCharPath, report)
}

func EncodeMouseReport(normX, normY int, buttons byte, wheel int8) []byte {
	ax := uint16(clampNorm(normX) * 32767 / 1000)
	ay := uint16(clampNorm(normY) * 32767 / 1000)
	return []byte{
		buttons & 0x07,
		byte(ax & 0xFF),
		byte(ax >> 8),
		byte(ay & 0xFF),
		byte(ay >> 8),
		byte(wheel),
	}
}

func EncodeKeyReport(modifier byte, keys ...byte) []byte {
	report := make([]byte, 8)
	report[0] = modifier
	for i := 0; i < len(keys) && i < 6; i++ {
		report[2+i] = keys[i]
	}
	return report
}

func EncodeHotkey(keys []string) (byte, []byte) {
	var mod byte
	var codes []byte
	for _, k := range keys {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "ctrl", "control", "lctrl":
			mod |= 0x01
		case "shift", "lshift":
			mod |= 0x02
		case "alt", "option", "lalt":
			mod |= 0x04
		case "meta", "super", "win", "cmd", "gui":
			mod |= 0x08
		case "rctrl":
			mod |= 0x10
		case "rshift":
			mod |= 0x20
		case "ralt":
			mod |= 0x40
		case "rmeta":
			mod |= 0x80
		default:
			if code, ok := keyNameToHIDUsage(k); ok {
				codes = append(codes, code)
			}
		}
	}
	return mod, codes
}

func buttonMask(button string) byte {
	switch strings.ToLower(button) {
	case "right":
		return 0x02
	case "middle":
		return 0x04
	default:
		return 0x01
	}
}

func clampNorm(v int) int {
	return clampInt(v, 0, 1000)
}

func clampCoord(v float64) int {
	return clampFloatToInt(v, 0, 1000)
}

func clampFloatToInt(v float64, minV, maxV int) int {
	if v <= float64(minV) {
		return minV
	}
	if v >= float64(maxV) {
		return maxV
	}
	return int(math.Round(v))
}

func roundInt(v float64) int {
	return int(math.Round(v))
}

func clampInt(v, minV, maxV int) int {
	if v < minV {
		return minV
	}
	if v > maxV {
		return maxV
	}
	return v
}

func keyNameToHIDUsage(name string) (byte, bool) {
	k := strings.ToLower(strings.TrimSpace(name))
	special := map[string]byte{
		"enter": 0x28, "return": 0x28, "esc": 0x29, "escape": 0x29,
		"backspace": 0x2A, "tab": 0x2B, "space": 0x2C, "delete": 0x4C,
		"right": 0x4F, "left": 0x50, "down": 0x51, "up": 0x52,
		"home": 0x4A, "end": 0x4D, "pageup": 0x4B, "pagedown": 0x4E,
	}
	if c, ok := special[k]; ok {
		return c, true
	}
	if len(k) == 1 {
		_, c, ok := runeToHIDUsage(rune(k[0]))
		return c, ok
	}
	return 0, false
}

func runeToHIDUsage(r rune) (byte, byte, bool) {
	switch {
	case r >= 'a' && r <= 'z':
		return 0, byte(0x04 + (r - 'a')), true
	case r >= 'A' && r <= 'Z':
		return 0x02, byte(0x04 + (r - 'A')), true
	case r >= '1' && r <= '9':
		return 0, byte(0x1E + (r - '1')), true
	case r == '0':
		return 0, 0x27, true
	case r == '\n':
		return 0, 0x28, true
	case r == '\t':
		return 0, 0x2B, true
	case r == ' ':
		return 0, 0x2C, true
	case r == '-':
		return 0, 0x2D, true
	case r == '=':
		return 0, 0x2E, true
	case r == '/':
		return 0, 0x38, true
	case r == '.':
		return 0, 0x37, true
	case r == ',':
		return 0, 0x36, true
	default:
		return 0, 0, false
	}
}

// D-Bus exported objects for BlueZ GattManager1 + LEAdvertisingManager1.

type objectManager struct {
	mgr *Manager
}

func (o *objectManager) GetManagedObjects() (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, *dbus.Error) {
	services, chars, descs := o.mgr.buildGATTProfile()
	objs := make(map[dbus.ObjectPath]map[string]map[string]dbus.Variant, len(services)+len(chars)+len(descs))
	for _, svc := range services {
		props, _ := svc.GetAll(gattServiceIface)
		objs[svc.path] = map[string]map[string]dbus.Variant{
			gattServiceIface: props,
		}
	}
	for _, c := range chars {
		props, _ := c.GetAll(gattCharIface)
		objs[c.path] = map[string]map[string]dbus.Variant{
			gattCharIface: props,
		}
	}
	for _, d := range descs {
		props, _ := d.GetAll(gattDescIface)
		objs[d.path] = map[string]map[string]dbus.Variant{
			gattDescIface: props,
		}
	}
	return objs, nil
}

type gattService struct {
	path    dbus.ObjectPath
	uuid    string
	primary bool
}

func (s *gattService) Get(iface, propName string) (dbus.Variant, *dbus.Error) {
	all, err := s.GetAll(iface)
	if err != nil {
		return dbus.Variant{}, err
	}
	v, ok := all[propName]
	if !ok {
		return dbus.Variant{}, dbus.MakeFailedError(errors.New("unknown property"))
	}
	return v, nil
}

func (s *gattService) GetAll(iface string) (map[string]dbus.Variant, *dbus.Error) {
	if iface != gattServiceIface {
		return nil, dbus.MakeFailedError(errors.New("unknown interface"))
	}
	return map[string]dbus.Variant{
		"UUID":    dbus.MakeVariant(s.uuid),
		"Primary": dbus.MakeVariant(s.primary),
	}, nil
}

func (s *gattService) Set(_, _ string, _ dbus.Variant) *dbus.Error {
	return dbus.MakeFailedError(errors.New("read-only property"))
}

type gattCharacteristic struct {
	mgr       *Manager
	path      dbus.ObjectPath
	service   dbus.ObjectPath
	uuid      string
	flags     []string
	value     []byte
	kind      string
	hasNotify bool
}

func (c *gattCharacteristic) isNotifying() bool {
	c.mgr.mu.RLock()
	defer c.mgr.mu.RUnlock()
	switch c.kind {
	case "kbd":
		return c.mgr.kbdNotifying
	case "mouse":
		return c.mgr.mouseNotify
	default:
		return false
	}
}

func (c *gattCharacteristic) ReadValue(_ map[string]dbus.Variant) ([]byte, *dbus.Error) {
	c.mgr.mu.RLock()
	defer c.mgr.mu.RUnlock()
	switch c.kind {
	case "proto":
		return []byte{c.mgr.protocolMode}, nil
	case "kbd":
		return append([]byte(nil), c.mgr.lastKbd...), nil
	case "mouse":
		return append([]byte(nil), c.mgr.lastMouse...), nil
	default:
		return append([]byte(nil), c.value...), nil
	}
}

func (c *gattCharacteristic) WriteValue(value []byte, _ map[string]dbus.Variant) *dbus.Error {
	c.mgr.mu.Lock()
	defer c.mgr.mu.Unlock()
	if c.kind == "proto" && len(value) > 0 {
		c.mgr.protocolMode = value[0]
	}
	return nil
}

func (c *gattCharacteristic) StartNotify() *dbus.Error {
	c.mgr.mu.Lock()
	if c.kind == "kbd" {
		c.mgr.kbdNotifying = true
	} else if c.kind == "mouse" {
		c.mgr.mouseNotify = true
	}
	c.mgr.mu.Unlock()
	return nil
}

func (c *gattCharacteristic) StopNotify() *dbus.Error {
	c.mgr.mu.Lock()
	if c.kind == "kbd" {
		c.mgr.kbdNotifying = false
	} else if c.kind == "mouse" {
		c.mgr.mouseNotify = false
	}
	c.mgr.mu.Unlock()
	return nil
}

func (c *gattCharacteristic) Get(iface, propName string) (dbus.Variant, *dbus.Error) {
	all, err := c.GetAll(iface)
	if err != nil {
		return dbus.Variant{}, err
	}
	v, ok := all[propName]
	if !ok {
		return dbus.Variant{}, dbus.MakeFailedError(errors.New("unknown property"))
	}
	return v, nil
}

func (c *gattCharacteristic) GetAll(iface string) (map[string]dbus.Variant, *dbus.Error) {
	if iface != gattCharIface {
		return nil, dbus.MakeFailedError(errors.New("unknown interface"))
	}
	val, _ := c.ReadValue(nil)
	props := map[string]dbus.Variant{
		"UUID":    dbus.MakeVariant(c.uuid),
		"Service": dbus.MakeVariant(c.service),
		"Flags":   dbus.MakeVariant(c.flags),
		"Value":   dbus.MakeVariant(val),
	}
	if c.hasNotify {
		props["Notifying"] = dbus.MakeVariant(c.isNotifying())
	}
	return props, nil
}

func (c *gattCharacteristic) Set(_, _ string, _ dbus.Variant) *dbus.Error {
	return dbus.MakeFailedError(errors.New("read-only property"))
}

type gattDescriptor struct {
	path     dbus.ObjectPath
	charPath dbus.ObjectPath
	uuid     string
	flags    []string
	value    []byte
}

func (d *gattDescriptor) ReadValue(_ map[string]dbus.Variant) ([]byte, *dbus.Error) {
	return append([]byte(nil), d.value...), nil
}

func (d *gattDescriptor) WriteValue(_ []byte, _ map[string]dbus.Variant) *dbus.Error {
	return dbus.MakeFailedError(errors.New("read-only descriptor"))
}

func (d *gattDescriptor) Get(iface, propName string) (dbus.Variant, *dbus.Error) {
	all, err := d.GetAll(iface)
	if err != nil {
		return dbus.Variant{}, err
	}
	v, ok := all[propName]
	if !ok {
		return dbus.Variant{}, dbus.MakeFailedError(errors.New("unknown property"))
	}
	return v, nil
}

func (d *gattDescriptor) GetAll(iface string) (map[string]dbus.Variant, *dbus.Error) {
	if iface != gattDescIface {
		return nil, dbus.MakeFailedError(errors.New("unknown interface"))
	}
	return map[string]dbus.Variant{
		"UUID":           dbus.MakeVariant(d.uuid),
		"Characteristic": dbus.MakeVariant(d.charPath),
		"Flags":          dbus.MakeVariant(d.flags),
		"Value":          dbus.MakeVariant(append([]byte(nil), d.value...)),
	}, nil
}

func (d *gattDescriptor) Set(_, _ string, _ dbus.Variant) *dbus.Error {
	return dbus.MakeFailedError(errors.New("read-only property"))
}

type leAdvertisement struct{}

func (a *leAdvertisement) Release() *dbus.Error { return nil }

func (a *leAdvertisement) Get(iface, propName string) (dbus.Variant, *dbus.Error) {
	all, err := a.GetAll(iface)
	if err != nil {
		return dbus.Variant{}, err
	}
	v, ok := all[propName]
	if !ok {
		return dbus.Variant{}, dbus.MakeFailedError(errors.New("unknown property"))
	}
	return v, nil
}

func (a *leAdvertisement) GetAll(iface string) (map[string]dbus.Variant, *dbus.Error) {
	if iface != leAdvIface {
		return nil, dbus.MakeFailedError(errors.New("unknown interface"))
	}
	return map[string]dbus.Variant{
		"Type":         dbus.MakeVariant("peripheral"),
		"ServiceUUIDs": dbus.MakeVariant([]string{"1812"}),
		"LocalName":    dbus.MakeVariant("PineaCAM-HID"),
		"Appearance":   dbus.MakeVariant(uint16(0x03C0)),
		"Discoverable": dbus.MakeVariant(true),
	}, nil
}

func (a *leAdvertisement) Set(_, _ string, _ dbus.Variant) *dbus.Error {
	return dbus.MakeFailedError(errors.New("read-only property"))
}
