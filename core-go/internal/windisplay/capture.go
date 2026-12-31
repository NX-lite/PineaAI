package windisplay

import "errors"

// ErrCaptureUnsupported is returned on non-Windows platforms where GDI screen capture is unavailable.
var ErrCaptureUnsupported = errors.New("windows display capture is only supported on windows")

// CapturedFrame holds an encoded JPEG monitor capture and its SHA-256 digest.
type CapturedFrame struct {
	JPEG   []byte
	Width  int
	Height int
	SHA256 [32]byte
}

// Capturer enumerates displays and captures JPEG frames from a selected monitor.
type Capturer interface {
	EnumMonitors() ([]MonitorInfo, VirtualDesktopBounds, error)
	CaptureMonitor(mon MonitorInfo, quality, maxW, maxH int) (CapturedFrame, error)
	Close() error
}
