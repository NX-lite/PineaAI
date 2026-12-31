//go:build windows

package windisplay

import (
	"crypto/sha256"
	"fmt"
	"image"
	"sync"
	"syscall"
	"unsafe"
)

const (
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79

	monitorInfoPrimary = 0x00000001
	srcCopy            = 0x00CC0020
	biRGB              = 0
	dibRGBColors       = 0
	dpiAwarePerMonV2   = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4
	dpiAwarePerMon     = 2
)

var (
	user32 = syscall.NewLazyDLL("user32.dll")
	gdi32  = syscall.NewLazyDLL("gdi32.dll")
	shcore = syscall.NewLazyDLL("shcore.dll")

	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDpiAwareness        = shcore.NewProc("SetProcessDpiAwareness")
	procGetSystemMetrics              = user32.NewProc("GetSystemMetrics")
	procEnumDisplayMonitors           = user32.NewProc("EnumDisplayMonitors")
	procGetMonitorInfoW               = user32.NewProc("GetMonitorInfoW")
	procEnumDisplayDevicesW           = user32.NewProc("EnumDisplayDevicesW")
	procGetDC                         = user32.NewProc("GetDC")
	procReleaseDC                     = user32.NewProc("ReleaseDC")

	procCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	procDeleteDC               = gdi32.NewProc("DeleteDC")
	procCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject           = gdi32.NewProc("SelectObject")
	procDeleteObject           = gdi32.NewProc("DeleteObject")
	procBitBlt                 = gdi32.NewProc("BitBlt")
	procGetDIBits              = gdi32.NewProc("GetDIBits")
)

type winRECT struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type winMONITORINFOEXW struct {
	CbSize    uint32
	RcMonitor winRECT
	RcWork    winRECT
	DwFlags   uint32
	SzDevice  [32]uint16
}

type winDISPLAYDEVICEW struct {
	Cb           uint32
	DeviceName   [32]uint16
	DeviceString [128]uint16
	StateFlags   uint32
	DeviceID     [128]uint16
	DeviceKey    [128]uint16
}

type winBITMAPINFOHEADER struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

var (
	dpiOnce sync.Once

	enumMu       sync.Mutex
	enumMonitors []MonitorInfo
	enumCallback = syscall.NewCallback(enumMonitorProc)
)

func enumMonitorProc(hMonitor, hdcMonitor, lprcMonitor, dwData uintptr) uintptr {
	var mi winMONITORINFOEXW
	mi.CbSize = uint32(unsafe.Sizeof(mi))
	r1, _, _ := procGetMonitorInfoW.Call(hMonitor, uintptr(unsafe.Pointer(&mi)))
	if r1 == 0 {
		return 1
	}

	name := syscall.UTF16ToString(mi.SzDevice[:])
	mon := MonitorInfo{
		Index:     len(enumMonitors),
		Name:      name,
		X:         int(mi.RcMonitor.Left),
		Y:         int(mi.RcMonitor.Top),
		Width:     int(mi.RcMonitor.Right - mi.RcMonitor.Left),
		Height:    int(mi.RcMonitor.Bottom - mi.RcMonitor.Top),
		IsPrimary: (mi.DwFlags & monitorInfoPrimary) != 0,
	}
	enumMonitors = append(enumMonitors, mon)
	return 1
}

// EnableDPIAwareness configures Per-Monitor V2 DPI awareness with fallback to shcore Per-Monitor v1.
func EnableDPIAwareness() error {
	dpiOnce.Do(func() {
		if procSetProcessDpiAwarenessContext.Find() == nil {
			r1, _, _ := procSetProcessDpiAwarenessContext.Call(dpiAwarePerMonV2)
			if r1 != 0 {
				return
			}
		}
		if procSetProcessDpiAwareness.Find() == nil {
			_, _, _ = procSetProcessDpiAwareness.Call(dpiAwarePerMon)
		}
	})
	return nil
}

// WindowsCapturer captures monitor rectangles via Win32 GDI.
type WindowsCapturer struct {
	mu      sync.Mutex
	dibBuf  []byte
	rgbaImg *image.RGBA
}

// NewCapturer initializes DPI awareness and returns a Windows GDI capturer.
func NewCapturer() (Capturer, error) {
	_ = EnableDPIAwareness()
	return &WindowsCapturer{}, nil
}

// EnumMonitors enumerates active displays and virtual desktop coordinates.
func (c *WindowsCapturer) EnumMonitors() ([]MonitorInfo, VirtualDesktopBounds, error) {
	_ = EnableDPIAwareness()

	desktop := VirtualDesktopBounds{
		X:      getSystemMetricInt(smXVirtualScreen),
		Y:      getSystemMetricInt(smYVirtualScreen),
		Width:  getSystemMetricInt(smCXVirtualScreen),
		Height: getSystemMetricInt(smCYVirtualScreen),
	}

	enumMu.Lock()
	enumMonitors = enumMonitors[:0]
	r1, _, callErr := procEnumDisplayMonitors.Call(0, 0, enumCallback, 0)
	monitors := make([]MonitorInfo, len(enumMonitors))
	copy(monitors, enumMonitors)
	enumMu.Unlock()

	if r1 == 0 {
		return nil, desktop, fmt.Errorf("EnumDisplayMonitors failed: %w", callErr)
	}

	adapters := enumerateDisplayAdapters()
	for i := range monitors {
		adapter := adapters[monitors[i].Name]
		monStr := queryMonitorDeviceString(monitors[i].Name)

		adapterName := adapter.deviceString
		if adapterName == "" {
			adapterName = monStr
		}
		monitors[i].AdapterName = adapterName
		monitors[i].IsVirtual = DetectVirtualAdapter(adapter.deviceString) ||
			DetectVirtualAdapter(adapter.deviceID) ||
			DetectVirtualAdapter(monStr) ||
			DetectVirtualAdapter(monitors[i].Name)
	}

	return monitors, desktop, nil
}

// CaptureMonitor captures mon via BitBlt + GetDIBits, scales if needed, and encodes JPEG.
func (c *WindowsCapturer) CaptureMonitor(mon MonitorInfo, quality, maxW, maxH int) (CapturedFrame, error) {
	if mon.Width <= 0 || mon.Height <= 0 {
		return CapturedFrame{}, fmt.Errorf("capture monitor %q: invalid size %dx%d", mon.Name, mon.Width, mon.Height)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	w, h := mon.Width, mon.Height

	hdcScreen, _, err := procGetDC.Call(0)
	if hdcScreen == 0 {
		return CapturedFrame{}, fmt.Errorf("GetDC failed: %w", err)
	}
	defer procReleaseDC.Call(0, hdcScreen)

	hdcMem, _, err := procCreateCompatibleDC.Call(hdcScreen)
	if hdcMem == 0 {
		return CapturedFrame{}, fmt.Errorf("CreateCompatibleDC failed: %w", err)
	}
	defer procDeleteDC.Call(hdcMem)

	hBitmap, _, err := procCreateCompatibleBitmap.Call(hdcScreen, uintptr(w), uintptr(h))
	if hBitmap == 0 {
		return CapturedFrame{}, fmt.Errorf("CreateCompatibleBitmap(%dx%d) failed: %w", w, h, err)
	}
	defer procDeleteObject.Call(hBitmap)

	hOld, _, err := procSelectObject.Call(hdcMem, hBitmap)
	if hOld == 0 {
		return CapturedFrame{}, fmt.Errorf("SelectObject failed: %w", err)
	}

	r1, _, bitErr := procBitBlt.Call(
		hdcMem,
		0, 0,
		uintptr(w), uintptr(h),
		hdcScreen,
		uintptr(int32(mon.X)), uintptr(int32(mon.Y)),
		srcCopy,
	)
	// Deselect bitmap before GetDIBits per Win32 GDI contract.
	_, _, _ = procSelectObject.Call(hdcMem, hOld)
	if r1 == 0 {
		return CapturedFrame{}, fmt.Errorf("BitBlt failed: %w", bitErr)
	}

	needBytes := w * h * 4
	if cap(c.dibBuf) < needBytes {
		c.dibBuf = make([]byte, needBytes)
	} else {
		c.dibBuf = c.dibBuf[:needBytes]
	}

	bmi := winBITMAPINFOHEADER{
		BiSize:        uint32(unsafe.Sizeof(winBITMAPINFOHEADER{})),
		BiWidth:       int32(w),
		BiHeight:      -int32(h), // negative height requests top-down DIB
		BiPlanes:      1,
		BiBitCount:    32,
		BiCompression: biRGB,
	}

	lines, _, dibErr := procGetDIBits.Call(
		hdcMem,
		hBitmap,
		0,
		uintptr(h),
		uintptr(unsafe.Pointer(&c.dibBuf[0])),
		uintptr(unsafe.Pointer(&bmi)),
		dibRGBColors,
	)
	if lines == 0 {
		return CapturedFrame{}, fmt.Errorf("GetDIBits failed: %w", dibErr)
	}

	if c.rgbaImg == nil || c.rgbaImg.Bounds().Dx() != w || c.rgbaImg.Bounds().Dy() != h {
		c.rgbaImg = image.NewRGBA(image.Rect(0, 0, w, h))
	}
	bgraToRGBA(c.dibBuf[:needBytes], c.rgbaImg.Pix[:needBytes])

	jpegBytes, outW, outH, err := EncodeAndFitJPEG(c.rgbaImg, quality, maxW, maxH)
	if err != nil {
		return CapturedFrame{}, err
	}

	return CapturedFrame{
		JPEG:   jpegBytes,
		Width:  outW,
		Height: outH,
		SHA256: sha256.Sum256(jpegBytes),
	}, nil
}

// Close releases capturer resources.
func (c *WindowsCapturer) Close() error {
	c.mu.Lock()
	c.dibBuf = nil
	c.rgbaImg = nil
	c.mu.Unlock()
	return nil
}

type adapterInfo struct {
	deviceString string
	deviceID     string
}

func enumerateDisplayAdapters() map[string]adapterInfo {
	out := make(map[string]adapterInfo)
	for i := uint32(0); ; i++ {
		var dd winDISPLAYDEVICEW
		dd.Cb = uint32(unsafe.Sizeof(dd))
		r1, _, _ := procEnumDisplayDevicesW.Call(0, uintptr(i), uintptr(unsafe.Pointer(&dd)), 0)
		if r1 == 0 {
			break
		}
		devName := syscall.UTF16ToString(dd.DeviceName[:])
		if devName != "" {
			out[devName] = adapterInfo{
				deviceString: syscall.UTF16ToString(dd.DeviceString[:]),
				deviceID:     syscall.UTF16ToString(dd.DeviceID[:]),
			}
		}
	}
	return out
}

func queryMonitorDeviceString(deviceName string) string {
	ptr, err := syscall.UTF16PtrFromString(deviceName)
	if err != nil {
		return ""
	}
	var dd winDISPLAYDEVICEW
	dd.Cb = uint32(unsafe.Sizeof(dd))
	r1, _, _ := procEnumDisplayDevicesW.Call(uintptr(unsafe.Pointer(ptr)), 0, uintptr(unsafe.Pointer(&dd)), 0)
	if r1 == 0 {
		return ""
	}
	return syscall.UTF16ToString(dd.DeviceString[:])
}

func getSystemMetricInt(index int) int {
	r1, _, _ := procGetSystemMetrics.Call(uintptr(index))
	return int(int32(r1))
}

func bgraToRGBA(src, dst []byte) {
	for i := 0; i+3 < len(src); i += 4 {
		dst[i+0] = src[i+2]
		dst[i+1] = src[i+1]
		dst[i+2] = src[i+0]
		dst[i+3] = 255
	}
}
