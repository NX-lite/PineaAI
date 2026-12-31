//go:build !windows

package windisplay

// EnableDPIAwareness is a no-op on non-Windows platforms.
func EnableDPIAwareness() error {
	return nil
}

// StubCapturer provides a non-Windows implementation of Capturer for cross-platform compilation and tests.
type StubCapturer struct{}

// NewCapturer returns a StubCapturer on non-Windows platforms.
func NewCapturer() (Capturer, error) {
	return &StubCapturer{}, nil
}

// EnumMonitors returns ErrCaptureUnsupported on non-Windows platforms.
func (s *StubCapturer) EnumMonitors() ([]MonitorInfo, VirtualDesktopBounds, error) {
	return nil, VirtualDesktopBounds{}, ErrCaptureUnsupported
}

// CaptureMonitor returns ErrCaptureUnsupported on non-Windows platforms.
func (s *StubCapturer) CaptureMonitor(_ MonitorInfo, _, _, _ int) (CapturedFrame, error) {
	return CapturedFrame{}, ErrCaptureUnsupported
}

// Close is a no-op.
func (s *StubCapturer) Close() error {
	return nil
}
