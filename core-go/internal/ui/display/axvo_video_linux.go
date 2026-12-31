//go:build linux

package display

import (
	"fmt"
	"image"
	"sync"
)

// AXVOVideoDisplay drives the MaixCAM2 MIPI DSI panel through AX_VO VideoLayer V0
// in native BT.601 NV12, matching DisplayAx's hardware color/orientation pipeline
// without any Python runtime.
type AXVOVideoDisplay struct {
	mu        sync.Mutex
	frontIdx  int
	seq       uint64
	closed    bool
	rotDeg    int
	mirror    bool
	backlight *PWMBacklight
}

func NewAXVOVideoDisplay(rotDeg int, mirror bool, bl *PWMBacklight) (*AXVOVideoDisplay, error) {
	if err := axvoVideoInit(); err != nil {
		return nil, err
	}
	return &AXVOVideoDisplay{
		rotDeg:    rotDeg,
		mirror:    mirror,
		backlight: bl,
	}, nil
}

func (d *AXVOVideoDisplay) Size() (int, int) { return LogicalW, LogicalH }

func (d *AXVOVideoDisplay) Present(frame *image.RGBA) error {
	if frame == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return fmt.Errorf("ax_vo video closed")
	}
	backIdx := 1 - d.frontIdx
	yPlane, uvPlane, err := axvoVideoBufferSlices(backIdx)
	if err != nil {
		return err
	}
	BlitRotatedNV12(frame, yPlane, uvPlane, PanelW, PanelW, d.rotDeg, d.mirror)
	d.seq++
	if err := axvoVideoSend(backIdx, d.seq); err != nil {
		return err
	}
	d.frontIdx = backIdx
	return nil
}

func (d *AXVOVideoDisplay) SetBacklight(percent int) error {
	if d.backlight != nil {
		return d.backlight.Set(percent)
	}
	return nil
}

func (d *AXVOVideoDisplay) Backlight() int {
	if d.backlight != nil {
		return d.backlight.Get()
	}
	return 80
}

func (d *AXVOVideoDisplay) BackendName() string {
	return fmt.Sprintf("ax_vo_video(%dx%d,nv12)", PanelW, PanelH)
}

func (d *AXVOVideoDisplay) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.closed {
		axvoVideoClose()
		d.closed = true
	}
	return nil
}
