//go:build linux

package display

import (
	"fmt"
	"image"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	drmIOCTLSetMaster          = 0x0000641e
	drmIOCTLDropMaster         = 0x0000641f
	drmIOCTLSetClientCap       = 0x4010640d
	drmIOCTLModeGetResources   = 0xc04064a0
	drmIOCTLModeGetCRTC        = 0xc06864a1
	drmIOCTLModeSetCRTC        = 0xc06864a2
	drmIOCTLModeGetEncoder     = 0xc01464a6
	drmIOCTLModeGetConnector   = 0xc05064a7
	drmIOCTLModeRMFB           = 0xc00464af
	drmIOCTLModePageFlip       = 0xc01864b0
	drmIOCTLModeCreateDumb     = 0xc02064b2
	drmIOCTLModeMapDumb        = 0xc01064b3
	drmIOCTLModeDestroyDumb    = 0xc00464b4
	drmIOCTLModeAddFB2         = 0xc06864b8
	drmClientCapUniversalPlane = 2

	drmFourCCAR24 = uint32('A') | uint32('R')<<8 | uint32('2')<<16 | uint32('4')<<24
	drmFourCCXR24 = uint32('X') | uint32('R')<<8 | uint32('2')<<16 | uint32('4')<<24
	drmFourCCRG24 = uint32('R') | uint32('G')<<8 | uint32('2')<<16 | uint32('4')<<24

	drmModeConnectorConnected = 1
	drmModeFlagNHSYNC         = 1 << 1
	drmModeFlagNVSYNC         = 1 << 3
)

type drmModeRes struct {
	FbIDPtr    uint64
	CrtcIDPtr  uint64
	ConnIDPtr  uint64
	EncIDPtr   uint64
	CountFBs   uint32
	CountCRTCs uint32
	CountConns uint32
	CountEncs  uint32
	MinW       uint32
	MaxW       uint32
	MinH       uint32
	MaxH       uint32
}

type drmModeModeInfo struct {
	Clock      uint32
	HDisplay   uint16
	HSyncStart uint16
	HSyncEnd   uint16
	HTotal     uint16
	HSkew      uint16
	VDisplay   uint16
	VSyncStart uint16
	VSyncEnd   uint16
	VTotal     uint16
	VScan      uint16
	VRefresh   uint32
	Flags      uint32
	Type       uint32
	Name       [32]byte
}

type drmModeCRTC struct {
	SetConnectorsPtr uint64
	CountConnectors  uint32
	CrtcID           uint32
	FbID             uint32
	X                uint32
	Y                uint32
	GammaSize        uint32
	ModeValid        uint32
	Mode             drmModeModeInfo
}

type drmModeGetConnector struct {
	EncodersPtr   uint64
	ModesPtr      uint64
	PropsPtr      uint64
	PropValuesPtr uint64
	CountModes    uint32
	CountProps    uint32
	CountEncoders uint32
	EncoderID     uint32
	ConnectorID   uint32
	ConnectorType uint32
	ConnectorTID  uint32
	Connection    uint32
	MMWidth       uint32
	MMHeight      uint32
	Subpixel      uint32
	Pad           uint32
}

type drmModeGetEncoder struct {
	EncoderID      uint32
	EncoderType    uint32
	CrtcID         uint32
	PossibleCRTCs  uint32
	PossibleClones uint32
}

type drmModeCreateDumb struct {
	Height uint32
	Width  uint32
	BPP    uint32
	Flags  uint32
	Handle uint32
	Pitch  uint32
	Size   uint64
}

type drmModeMapDumb struct {
	Handle uint32
	Pad    uint32
	Offset uint64
}

type drmModeDestroyDumb struct {
	Handle uint32
}

type drmModeFBCmd2 struct {
	FbID        uint32
	Width       uint32
	Height      uint32
	PixelFormat uint32
	Flags       uint32
	Handles     [4]uint32
	Pitches     [4]uint32
	Offsets     [4]uint32
	Modifier    [4]uint64
}

type drmModePageFlip struct {
	CrtcID   uint32
	FbID     uint32
	Flags    uint32
	Reserved uint32
	UserData uint64
}

type drmBuffer struct {
	handle uint32
	pitch  uint32
	size   uint64
	fbID   uint32
	data   []byte
}

// DRMDisplay drives MaixCAM2 MIPI DSI directly via /dev/dri/card0 dumb buffers.
type DRMDisplay struct {
	mu        sync.Mutex
	fd        int
	crtcID    uint32
	connID    uint32
	mode      drmModeModeInfo
	savedCRTC drmModeCRTC
	haveSaved bool
	buffers   [2]drmBuffer
	frontIdx  int
	fourcc    uint32
	rotDeg    int
	mirror    bool
	backlight *PWMBacklight
}

func ioctlPtr(fd int, req uintptr, arg unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}

func NewDRMDisplay(rotDeg int, mirror bool, bl *PWMBacklight) (*DRMDisplay, error) {
	fd, err := syscall.Open("/dev/dri/card0", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open /dev/dri/card0: %w", err)
	}
	d := &DRMDisplay{
		fd:        fd,
		rotDeg:    rotDeg,
		mirror:    mirror,
		backlight: bl,
	}
	if err := d.init(); err != nil {
		_ = d.Close()
		return nil, err
	}
	return d, nil
}

func maixPanelMode480x640() drmModeModeInfo {
	var m drmModeModeInfo
	m.Clock = 24750
	m.HDisplay = 480
	m.HSyncStart = 510
	m.HSyncEnd = 558
	m.HTotal = 588
	m.VDisplay = 640
	m.VSyncStart = 670
	m.VSyncEnd = 680
	m.VTotal = 710
	m.VRefresh = 59
	m.Flags = drmModeFlagNHSYNC | drmModeFlagNVSYNC
	copy(m.Name[:], "480x640@59")
	return m
}

func (d *DRMDisplay) init() error {
	_ = ioctlPtr(d.fd, drmIOCTLSetMaster, nil)
	capReq := struct{ cap, val uint64 }{drmClientCapUniversalPlane, 1}
	_ = ioctlPtr(d.fd, drmIOCTLSetClientCap, unsafe.Pointer(&capReq))

	var res drmModeRes
	if err := ioctlPtr(d.fd, drmIOCTLModeGetResources, unsafe.Pointer(&res)); err != nil {
		return fmt.Errorf("drm get resources: %w", err)
	}
	crtcs := make([]uint32, maxInt(1, int(res.CountCRTCs)))
	conns := make([]uint32, maxInt(1, int(res.CountConns)))
	res.CrtcIDPtr = uint64(uintptr(unsafe.Pointer(&crtcs[0])))
	res.ConnIDPtr = uint64(uintptr(unsafe.Pointer(&conns[0])))
	res.FbIDPtr = 0
	res.EncIDPtr = 0
	res.CountFBs = 0
	res.CountEncs = 0
	if err := ioctlPtr(d.fd, drmIOCTLModeGetResources, unsafe.Pointer(&res)); err != nil {
		return fmt.Errorf("drm get resources ids: %w", err)
	}

	var chosenConn uint32
	var chosenEnc uint32
	var chosenModes []drmModeModeInfo
	for _, cid := range conns[:res.CountConns] {
		var conn drmModeGetConnector
		conn.ConnectorID = cid
		if err := ioctlPtr(d.fd, drmIOCTLModeGetConnector, unsafe.Pointer(&conn)); err != nil {
			continue
		}
		if conn.Connection != drmModeConnectorConnected {
			continue
		}
		modes := make([]drmModeModeInfo, maxInt(1, int(conn.CountModes)))
		encs := make([]uint32, maxInt(1, int(conn.CountEncoders)))
		conn.ModesPtr = uint64(uintptr(unsafe.Pointer(&modes[0])))
		conn.EncodersPtr = uint64(uintptr(unsafe.Pointer(&encs[0])))
		conn.PropsPtr = 0
		conn.PropValuesPtr = 0
		conn.CountProps = 0
		if err := ioctlPtr(d.fd, drmIOCTLModeGetConnector, unsafe.Pointer(&conn)); err != nil {
			continue
		}
		chosenConn = cid
		chosenEnc = conn.EncoderID
		if chosenEnc == 0 && conn.CountEncoders > 0 {
			chosenEnc = encs[0]
		}
		chosenModes = modes[:conn.CountModes]
		break
	}
	if chosenConn == 0 {
		return fmt.Errorf("drm: no connected connector")
	}
	d.connID = chosenConn

	var crtcID uint32
	if chosenEnc != 0 {
		var enc drmModeGetEncoder
		enc.EncoderID = chosenEnc
		if err := ioctlPtr(d.fd, drmIOCTLModeGetEncoder, unsafe.Pointer(&enc)); err == nil {
			crtcID = enc.CrtcID
		}
	}
	if crtcID == 0 && res.CountCRTCs > 0 {
		crtcID = crtcs[0]
	}
	if crtcID == 0 {
		return fmt.Errorf("drm: no active crtc")
	}
	d.crtcID = crtcID

	d.savedCRTC.CrtcID = crtcID
	if err := ioctlPtr(d.fd, drmIOCTLModeGetCRTC, unsafe.Pointer(&d.savedCRTC)); err == nil {
		d.haveSaved = true
	}

	// Prefer active CRTC 480x640 mode, else connector 480x640, else MaixCAM2 exact panel timing.
	if d.haveSaved && d.savedCRTC.ModeValid != 0 && d.savedCRTC.Mode.HDisplay == PanelW && d.savedCRTC.Mode.VDisplay == PanelH {
		d.mode = d.savedCRTC.Mode
	} else {
		found := false
		for _, m := range chosenModes {
			if m.HDisplay == PanelW && m.VDisplay == PanelH {
				d.mode = m
				found = true
				break
			}
		}
		if !found {
			d.mode = maixPanelMode480x640()
		}
	}

	// Create 2 dumb buffers. Try RG24 (24bpp) first since MaixCAM2 plane 28 supports RG24 natively,
	// then fallback to AR24/XR24.
	var lastErr error
	for _, cand := range []struct {
		bpp    uint32
		fourcc uint32
	}{
		{24, drmFourCCRG24},
		{32, drmFourCCAR24},
		{32, drmFourCCXR24},
	} {
		b0, err0 := d.createBuffer(cand.bpp, cand.fourcc)
		if err0 != nil {
			lastErr = err0
			continue
		}
		b1, err1 := d.createBuffer(cand.bpp, cand.fourcc)
		if err1 != nil {
			d.destroyBuffer(&b0)
			lastErr = err1
			continue
		}
		d.buffers = [2]drmBuffer{b0, b1}
		d.fourcc = cand.fourcc
		lastErr = nil
		break
	}
	if lastErr != nil {
		return fmt.Errorf("drm dumb buffers (%s): %w", strings.TrimSpace(string(d.mode.Name[:])), lastErr)
	}

	// SetCRTC onto front buffer
	if err := d.setCRTC(d.buffers[0].fbID); err != nil {
		return fmt.Errorf("drm initial setcrtc: %w", err)
	}
	d.frontIdx = 0
	return nil
}

func (d *DRMDisplay) createBuffer(bpp, fourcc uint32) (drmBuffer, error) {
	var creq drmModeCreateDumb
	creq.Width = PanelW
	creq.Height = PanelH
	creq.BPP = bpp
	if err := ioctlPtr(d.fd, drmIOCTLModeCreateDumb, unsafe.Pointer(&creq)); err != nil {
		return drmBuffer{}, fmt.Errorf("create_dumb(%dx%d@%d): %w", PanelW, PanelH, bpp, err)
	}
	buf := drmBuffer{
		handle: creq.Handle,
		pitch:  creq.Pitch,
		size:   creq.Size,
	}

	var fbCmd drmModeFBCmd2
	fbCmd.Width = PanelW
	fbCmd.Height = PanelH
	fbCmd.PixelFormat = fourcc
	fbCmd.Handles[0] = buf.handle
	fbCmd.Pitches[0] = buf.pitch
	if err := ioctlPtr(d.fd, drmIOCTLModeAddFB2, unsafe.Pointer(&fbCmd)); err != nil {
		d.destroyBuffer(&buf)
		return drmBuffer{}, fmt.Errorf("addfb2(%#x): %w", fourcc, err)
	}
	buf.fbID = fbCmd.FbID

	var mreq drmModeMapDumb
	mreq.Handle = buf.handle
	if err := ioctlPtr(d.fd, drmIOCTLModeMapDumb, unsafe.Pointer(&mreq)); err != nil {
		d.destroyBuffer(&buf)
		return drmBuffer{}, fmt.Errorf("map_dumb: %w", err)
	}
	data, err := syscall.Mmap(d.fd, int64(mreq.Offset), int(buf.size), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		d.destroyBuffer(&buf)
		return drmBuffer{}, fmt.Errorf("mmap dumb: %w", err)
	}
	buf.data = data
	return buf, nil
}

func (d *DRMDisplay) destroyBuffer(buf *drmBuffer) {
	if buf.data != nil {
		_ = syscall.Munmap(buf.data)
		buf.data = nil
	}
	if buf.fbID != 0 {
		id := buf.fbID
		_ = ioctlPtr(d.fd, drmIOCTLModeRMFB, unsafe.Pointer(&id))
		buf.fbID = 0
	}
	if buf.handle != 0 {
		req := drmModeDestroyDumb{Handle: buf.handle}
		_ = ioctlPtr(d.fd, drmIOCTLModeDestroyDumb, unsafe.Pointer(&req))
		buf.handle = 0
	}
}

func (d *DRMDisplay) setCRTC(fbID uint32) error {
	conn := d.connID
	var crtc drmModeCRTC
	crtc.SetConnectorsPtr = uint64(uintptr(unsafe.Pointer(&conn)))
	crtc.CountConnectors = 1
	crtc.CrtcID = d.crtcID
	crtc.FbID = fbID
	crtc.ModeValid = 1
	crtc.Mode = d.mode
	return ioctlPtr(d.fd, drmIOCTLModeSetCRTC, unsafe.Pointer(&crtc))
}

func (d *DRMDisplay) Size() (int, int) { return LogicalW, LogicalH }

func (d *DRMDisplay) Present(frame *image.RGBA) error {
	if frame == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fd < 0 {
		return fmt.Errorf("drm closed")
	}
	backIdx := 1 - d.frontIdx
	buf := &d.buffers[backIdx]
	pxFmt := FormatXRGB8888
	if d.fourcc == drmFourCCRG24 {
		pxFmt = FormatRGB888
	}
	BlitRotatedRGBA(frame, buf.data, int(buf.pitch), d.rotDeg, d.mirror, pxFmt, nil)
	if err := d.setCRTC(buf.fbID); err != nil {
		return err
	}
	d.frontIdx = backIdx
	return nil
}

func (d *DRMDisplay) SetBacklight(percent int) error {
	if d.backlight != nil {
		return d.backlight.Set(percent)
	}
	return nil
}

func (d *DRMDisplay) Backlight() int {
	if d.backlight != nil {
		return d.backlight.Get()
	}
	return 80
}

func (d *DRMDisplay) BackendName() string {
	return fmt.Sprintf("drm(%s)", fourccName(d.fourcc))
}

func fourccName(c uint32) string {
	return string([]byte{byte(c), byte(c >> 8), byte(c >> 16), byte(c >> 24)})
}

func (d *DRMDisplay) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fd >= 0 {
		if d.haveSaved && d.savedCRTC.FbID != 0 {
			conn := d.connID
			restore := d.savedCRTC
			restore.SetConnectorsPtr = uint64(uintptr(unsafe.Pointer(&conn)))
			restore.CountConnectors = 1
			_ = ioctlPtr(d.fd, drmIOCTLModeSetCRTC, unsafe.Pointer(&restore))
		}
		d.destroyBuffer(&d.buffers[0])
		d.destroyBuffer(&d.buffers[1])
		_ = ioctlPtr(d.fd, drmIOCTLDropMaster, nil)
		_ = syscall.Close(d.fd)
		d.fd = -1
	}
	return nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
