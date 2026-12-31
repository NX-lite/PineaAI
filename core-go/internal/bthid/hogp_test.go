package bthid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestGracefulFallbackAndEncoding(t *testing.T) {
	mgr := NewManager()
	mgr.Start(context.Background())
	defer mgr.Close()

	st := mgr.Status()
	if runtime.GOOS != "linux" {
		if st.Available {
			t.Fatalf("expected unavailable on %s", runtime.GOOS)
		}
		if st.Reason == "" {
			t.Fatalf("expected non-empty fallback reason")
		}
		if err := mgr.ExecuteAction(context.Background(), HIDAction{Action: "click", X: 500, Y: 500}); err == nil {
			t.Fatalf("expected ExecuteAction error when unavailable")
		}
	}

	// Verify float JSON coordinates and mouse_button payload unmarshal cleanly.
	var clickAct HIDAction
	if err := json.Unmarshal([]byte(`{"action":"click","x":500.0,"y":249.6,"button":"left"}`), &clickAct); err != nil {
		t.Fatalf("unmarshal float coordinates: %v", err)
	}
	if roundInt(clickAct.X) != 500 || roundInt(clickAct.Y) != 250 {
		t.Fatalf("unexpected rounded coords: x=%d y=%d", roundInt(clickAct.X), roundInt(clickAct.Y))
	}

	var btnAct HIDAction
	if err := json.Unmarshal([]byte(`{"action":"mouse_button","button":"right","down":true,"x":300.0,"y":400.0}`), &btnAct); err != nil {
		t.Fatalf("unmarshal mouse_button: %v", err)
	}
	if btnAct.Action != "mouse_button" || !btnAct.Down || btnAct.Button != "right" || roundInt(btnAct.X) != 300 {
		t.Fatalf("unexpected mouse_button action: %+v", btnAct)
	}

	mouse := EncodeMouseReport(500, 1000, 0x01, -2)
	if len(mouse) != 6 || mouse[0] != 0x01 || mouse[5] != 0xFE {
		t.Fatalf("unexpected mouse report: %v", mouse)
	}

	mod, codes := EncodeHotkey([]string{"ctrl", "c"})
	if mod != 0x01 || len(codes) != 1 || codes[0] != 0x06 {
		t.Fatalf("unexpected hotkey encoding: mod=%#x codes=%v", mod, codes)
	}
	kbd := EncodeKeyReport(mod, codes...)
	if len(kbd) != 8 || kbd[0] != 0x01 || kbd[2] != 0x06 {
		t.Fatalf("unexpected key report: %v", kbd)
	}
}

func TestHOGPGATTProfileDescriptorsPropertiesAndAdvertisement(t *testing.T) {
	mgr := NewManager()
	om := &objectManager{mgr: mgr}
	objs, dbusErr := om.GetManagedObjects()
	if dbusErr != nil {
		t.Fatalf("GetManagedObjects: %v", dbusErr)
	}

	// Verify HID (1812), DIS (180A), and Battery (180F) services exist.
	for path, expectedUUID := range map[dbus.ObjectPath]string{
		hidServicePath: "1812",
		disServicePath: "180A",
		basServicePath: "180F",
	} {
		ifaces, ok := objs[path]
		if !ok {
			t.Fatalf("missing service %s", path)
		}
		svcProps, ok := ifaces[gattServiceIface]
		if !ok || svcProps["UUID"].Value() != expectedUUID || svcProps["Primary"].Value() != true {
			t.Fatalf("unexpected service props for %s: %+v", path, ifaces)
		}
	}

	// Verify DIS PnP ID (2A50) and Battery Level (2A19) belong to their respective services.
	if got := objs[disPnPIDCharPath][gattCharIface]["Service"].Value(); got != disServicePath {
		t.Fatalf("2A50 Service=%v, want %v", got, disServicePath)
	}
	if got := objs[disPnPIDCharPath][gattCharIface]["UUID"].Value(); got != "2A50" {
		t.Fatalf("2A50 UUID=%v", got)
	}
	if got := objs[basLevelCharPath][gattCharIface]["Service"].Value(); got != basServicePath {
		t.Fatalf("2A19 Service=%v, want %v", got, basServicePath)
	}
	if got := objs[basLevelCharPath][gattCharIface]["UUID"].Value(); got != "2A19" {
		t.Fatalf("2A19 UUID=%v", got)
	}

	// Verify Report Reference descriptors (0x2908) for Keyboard ([1,1]) and Mouse ([2,1]).
	descExpect := map[dbus.ObjectPath]struct {
		charPath dbus.ObjectPath
		val      []byte
	}{
		hidKbdReportDescPath: {charPath: hidKbdReportCharPath, val: []byte{0x01, 0x01}},
		hidMouseDescPath:     {charPath: hidMouseCharPath, val: []byte{0x02, 0x01}},
	}
	for descPath, want := range descExpect {
		ifaces, ok := objs[descPath]
		if !ok {
			t.Fatalf("missing descriptor %s", descPath)
		}
		props, ok := ifaces[gattDescIface]
		if !ok {
			t.Fatalf("missing %s interface on %s", gattDescIface, descPath)
		}
		if props["UUID"].Value() != reportRefDescUUID {
			t.Fatalf("descriptor %s UUID=%v, want %s", descPath, props["UUID"].Value(), reportRefDescUUID)
		}
		if props["Characteristic"].Value() != want.charPath {
			t.Fatalf("descriptor %s Characteristic=%v, want %v", descPath, props["Characteristic"].Value(), want.charPath)
		}
		gotVal, _ := props["Value"].Value().([]byte)
		if !bytes.Equal(gotVal, want.val) {
			t.Fatalf("descriptor %s Value=%v, want %v", descPath, gotVal, want.val)
		}
	}

	// Verify 2A4D characteristics include Notifying property in GetAll & toggle via StartNotify/StopNotify.
	services, chars, descs := mgr.buildGATTProfile()
	svcVal, err := services[0].Get(gattServiceIface, "UUID")
	if err != nil || svcVal.Value() != "1812" {
		t.Fatalf("gattService.Get failed: val=%v err=%v", svcVal, err)
	}
	if setErr := services[0].Set(gattServiceIface, "UUID", dbus.MakeVariant("0000")); setErr == nil {
		t.Fatal("expected read-only error on gattService.Set")
	}

	var kbdChar *gattCharacteristic
	for _, c := range chars {
		if c.path == hidKbdReportCharPath {
			kbdChar = c
			break
		}
	}
	if kbdChar == nil {
		t.Fatal("missing kbd characteristic")
	}
	if v, err := kbdChar.Get(gattCharIface, "Notifying"); err != nil || v.Value() != false {
		t.Fatalf("expected initial Notifying=false, got %v err=%v", v, err)
	}
	_ = kbdChar.StartNotify()
	allProps, err := kbdChar.GetAll(gattCharIface)
	if err != nil || allProps["Notifying"].Value() != true {
		t.Fatalf("expected Notifying=true after StartNotify, got %+v err=%v", allProps, err)
	}
	_ = kbdChar.StopNotify()

	// Verify gattDescriptor ReadValue & Properties.Get.
	readDesc, err := descs[0].ReadValue(nil)
	if err != nil || !bytes.Equal(readDesc, []byte{0x01, 0x01}) {
		t.Fatalf("descriptor ReadValue=%v err=%v", readDesc, err)
	}
	if v, err := descs[0].Get(gattDescIface, "UUID"); err != nil || v.Value() != reportRefDescUUID {
		t.Fatalf("descriptor Get UUID=%v err=%v", v, err)
	}

	// Verify LEAdvertisement1 includes Discoverable: true.
	adv := &leAdvertisement{}
	advProps, err := adv.GetAll(leAdvIface)
	if err != nil || advProps["Discoverable"].Value() != true {
		t.Fatalf("expected Discoverable=true on leAdvertisement, got %+v err=%v", advProps, err)
	}
}

func TestPerDevicePairedTrackingAndDisconnectClear(t *testing.T) {
	mgr := NewManager()
	devA := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_01")
	devB := dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB_CC_DD_EE_02")

	// Device A connects and pairs.
	mgr.applyDeviceProperties(devA, map[string]dbus.Variant{
		"Connected": dbus.MakeVariant(true),
		"Paired":    dbus.MakeVariant(true),
	})
	if !mgr.Status().Paired {
		t.Fatal("expected Paired=true when devA connected")
	}

	// Unrelated Device B reports Paired=false, Connected=false -> must not clobber Device A.
	mgr.applyDeviceProperties(devB, map[string]dbus.Variant{
		"Connected": dbus.MakeVariant(false),
		"Paired":    dbus.MakeVariant(false),
	})
	if !mgr.Status().Paired {
		t.Fatal("unrelated devB must not clear devA paired state")
	}

	// Device A disconnects (Paired remains true in BlueZ cache, Connected becomes false) -> must clear active paired state.
	mgr.applyDeviceProperties(devA, map[string]dbus.Variant{
		"Connected": dbus.MakeVariant(false),
	})
	if mgr.Status().Paired {
		t.Fatal("expected Paired=false after devA disconnects")
	}

	// Device A reconnects -> active again; removing Device A clears it.
	mgr.applyDeviceProperties(devA, map[string]dbus.Variant{
		"Connected": dbus.MakeVariant(true),
	})
	if !mgr.Status().Paired {
		t.Fatal("expected Paired=true on devA reconnect")
	}
	mgr.removeDevice(devA)
	if mgr.Status().Paired {
		t.Fatal("expected Paired=false after devA removed")
	}
}

func TestExecuteActionValidationClampingAndStepsCap(t *testing.T) {
	mgr := NewManager()
	var mu sync.Mutex
	var mouseReports [][]byte
	mgr.available = true
	mgr.emitFn = func(path dbus.ObjectPath, report []byte) error {
		if path == hidMouseCharPath {
			mu.Lock()
			mouseReports = append(mouseReports, append([]byte(nil), report...))
			mu.Unlock()
		}
		return nil
	}

	// Reject NaN and Inf floats.
	for _, bad := range []HIDAction{
		{Action: "move_abs", X: math.NaN(), Y: 100},
		{Action: "move_abs", X: 100, Y: math.Inf(1)},
		{Action: "scroll", X: 0, Y: 0, DY: math.Inf(-1)},
		{Action: "drag", X1: math.NaN(), Y1: 0, X2: 100, Y2: 100},
	} {
		err := mgr.ExecuteAction(context.Background(), bad)
		if !errors.Is(err, ErrInvalidAction) {
			t.Fatalf("expected ErrInvalidAction for %+v, got %v", bad, err)
		}
	}

	// Out-of-range finite floats clamp cleanly to [0, 1000] without int overflow.
	if err := mgr.ExecuteAction(context.Background(), HIDAction{Action: "move_abs", X: 1e308, Y: -99999}); err != nil {
		t.Fatalf("move_abs extreme clamp failed: %v", err)
	}
	mgr.mu.RLock()
	gotX, gotY := mgr.lastX, mgr.lastY
	mgr.mu.RUnlock()
	if gotX != 1000 || gotY != 0 {
		t.Fatalf("expected clamped coords (1000, 0), got (%d, %d)", gotX, gotY)
	}

	// drag steps > 200 are capped to 200.
	mgr.dragStepDelay = 50 * time.Microsecond

	mu.Lock()
	mouseReports = nil
	mu.Unlock()

	if err := mgr.ExecuteAction(context.Background(), HIDAction{
		Action: "drag", X1: 0, Y1: 0, X2: 100, Y2: 100, Steps: 9999,
	}); err != nil {
		t.Fatalf("drag failed: %v", err)
	}
	mu.Lock()
	count := len(mouseReports)
	mu.Unlock()
	// 201 step moves (0..200) + 1 final release = 202 reports.
	if count != 202 {
		t.Fatalf("expected 202 mouse reports for capped 200-step drag, got %d", count)
	}
}

func TestExecuteActionEStopMidDragAndTypeCallsReleaseAll(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action HIDAction
	}{
		{
			name:   "drag",
			action: HIDAction{Action: "drag", X1: 0, Y1: 0, X2: 1000, Y2: 1000, Steps: 80, Button: "left"},
		},
		{
			name:   "type",
			action: HIDAction{Action: "type", Text: "abcdefghijklmnopqrstuvwxyz0123456789"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewManager()
			var mu sync.Mutex
			var lastMouse []byte
			var lastKbd []byte
			mgr.available = true
			mgr.emitFn = func(path dbus.ObjectPath, report []byte) error {
				mu.Lock()
				switch path {
				case hidMouseCharPath:
					lastMouse = append([]byte(nil), report...)
				case hidKbdReportCharPath:
					lastKbd = append([]byte(nil), report...)
				}
				mu.Unlock()
				return nil
			}

			errCh := make(chan error, 1)
			go func() {
				errCh <- mgr.ExecuteAction(context.Background(), tc.action)
			}()

			time.Sleep(35 * time.Millisecond)
			mgr.SetEStop(true)

			select {
			case err := <-errCh:
				if !errors.Is(err, ErrEStopActive) {
					t.Fatalf("expected ErrEStopActive, got %v", err)
				}
			case <-time.After(1 * time.Second):
				t.Fatal("ExecuteAction did not abort promptly on E-Stop")
			}

			mu.Lock()
			mReport := append([]byte(nil), lastMouse...)
			kReport := append([]byte(nil), lastKbd...)
			mu.Unlock()

			if len(mReport) != 6 || mReport[0] != 0 {
				t.Fatalf("expected mouse releaseAll report (buttons=0), got %v", mReport)
			}
			if !bytes.Equal(kReport, make([]byte, 8)) {
				t.Fatalf("expected kbd releaseAll report (all zeros), got %v", kReport)
			}
		})
	}
}
