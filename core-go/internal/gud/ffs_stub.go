//go:build !linux

package gud

import (
	"context"
	"errors"
)

// ErrFFSUnsupported indicates FunctionFS is only available on Linux.
var ErrFFSUnsupported = errors.New("gud: USB FunctionFS is only supported on Linux")

// FFSDevice is a non-Linux stub.
type FFSDevice struct {
	dir      string
	fb       *Framebuffer
	protocol Protocol
}

// NewFFSDevice creates a stub FunctionFS device on non-Linux platforms.
func NewFFSDevice(ffsDir string, fb *Framebuffer) *FFSDevice {
	return NewFFSDeviceWithProtocol(ffsDir, fb, ProtocolAuto)
}

// NewFFSDeviceWithProtocol creates a stub FunctionFS device with explicit protocol.
func NewFFSDeviceWithProtocol(ffsDir string, fb *Framebuffer, protocol Protocol) *FFSDevice {
	if protocol == "" {
		protocol = ProtocolAuto
	}
	return &FFSDevice{dir: ffsDir, fb: fb, protocol: protocol}
}

// Run returns ErrFFSUnsupported on non-Linux hosts.
func (d *FFSDevice) Run(ctx context.Context) error {
	_ = ctx
	return ErrFFSUnsupported
}
