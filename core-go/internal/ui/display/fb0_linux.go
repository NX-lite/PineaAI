//go:build linux

package display

import (
	"fmt"
	"image"
	"sync"
	"syscall"
	"unsafe"
)

const (
	fbioGetVScreenInfo = 0x4600
	fbioPutVScreenInfo = 0x4601
	fbioGetFScreenInfo = 0x4602
	fbioPanDisplay     = 0x4606
)

type fbBitfield struct {
	Offset   uint32
	Length   uint32
	MsbRight uint32
}

type fbVarScreeninfo struct {
	Xres         uint32
	Yres         uint32
	XresVirtual  uint32
	YresVirtual  uint32
	Xoffset      uint32
	Yoffset      uint32
	BitsPerPixel uint32
	Grayscale    uint32
	Red          fbBitfield
	Green        fbBitfield
	Blue         fbBitfield
	Transp       fbBitfield
	Nonstd       uint32
	Activate     uint32
	Height       uint32
	Width        uint32
	AccelFlags   uint32
	Pixclock     uint32
	LeftMargin   uint32
	RightMargin  uint32
	UpperMargin  uint32
	LowerMargin  uint32
	HsyncLen     uint32
	VsyncLen     uint32
	Sync         uint32
	Vmode        uint32
	Rotate       uint32
	Colorspace   uint32
	Reserved     [4]uint32
}

type fbFixScreeninfo struct {
	ID         [16]byte
	SmemStart  uint64
	SmemLen    uint32
	Type       uint32
	TypeAux    uint32
	Visual     uint32
	Xpanstep   uint16
	Ypanstep   uint16
	Ywrapstep  uint16
	LineLength uint32
	MmioStart  uint64
	MmioLen    uint32
	Accel      uint32
	Cap        uint16
	Reserved   [2]uint16
}

// FBDisplay drives /dev/fb0 with AX_VO DSI pub/graphic layer setup and double buffering.
type FBDisplay struct {
	mu        sync.Mutex
	fd        int
	vinfo     fbVarScreeninfo
	finfo     fbFixScreeninfo
	data      []byte
	frontIdx  int
	doubleBuf bool
	axvoBound bool
	layout    FBLayout
	rotDeg    int
	mirror    bool
	backlight *PWMBacklight
}

func NewFBDisplay(path string, rotDeg int, mirror bool, bl *PWMBacklight) (*FBDisplay, error) {
	if path == "" {
		path = "/dev/fb0"
	}
	if err := axvoPrepare(); err != nil {
		return nil, err
	}
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		axvoClose()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	d := &FBDisplay{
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

func (d *FBDisplay) init() error {
	if err := ioctlPtr(d.fd, fbioGetVScreenInfo, unsafe.Pointer(&d.vinfo)); err != nil {
		return fmt.Errorf("fb0 get vscreeninfo: %w", err)
	}
	// Configure clean 32-bit ARGB8888 (AR24: B at byte 0, G at 1, R at 2, A at 3) matching AX_VO G layer.
	d.vinfo.BitsPerPixel = 32
	d.vinfo.Xoffset = 0
	d.vinfo.Yoffset = 0
	d.vinfo.Red = fbBitfield{Offset: 16, Length: 8}
	d.vinfo.Green = fbBitfield{Offset: 8, Length: 8}
	d.vinfo.Blue = fbBitfield{Offset: 0, Length: 8}
	d.vinfo.Transp = fbBitfield{Offset: 24, Length: 8}
	_ = ioctlPtr(d.fd, fbioPutVScreenInfo, unsafe.Pointer(&d.vinfo))
	_ = ioctlPtr(d.fd, fbioGetVScreenInfo, unsafe.Pointer(&d.vinfo))

	if err := axvoBindGraphicLayer(); err != nil {
		return err
	}
	d.axvoBound = true

	if err := ioctlPtr(d.fd, fbioGetFScreenInfo, unsafe.Pointer(&d.finfo)); err != nil {
		return fmt.Errorf("fb0 get fscreeninfo: %w", err)
	}
	if d.finfo.SmemLen == 0 || d.vinfo.Xres < PanelW || d.vinfo.Yres < PanelH {
		return fmt.Errorf("fb0 invalid geometry %dx%d smem=%d", d.vinfo.Xres, d.vinfo.Yres, d.finfo.SmemLen)
	}
	data, err := syscall.Mmap(d.fd, 0, int(d.finfo.SmemLen), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return fmt.Errorf("fb0 mmap(%d): %w", d.finfo.SmemLen, err)
	}
	d.data = data
	d.doubleBuf = d.vinfo.YresVirtual >= d.vinfo.Yres*2 && int(d.finfo.LineLength)*int(d.vinfo.Yres)*2 <= int(d.finfo.SmemLen)
	// AX_VO G layer scans out AR24 (B=0, G=8, R=16, A=24 in little-endian u32).
	d.layout = FBLayout{
		BPP:  32,
		ROff: 16,
		GOff: 8,
		BOff: 0,
		AOff: 24,
	}
	return nil
}

func (d *FBDisplay) Size() (int, int) { return LogicalW, LogicalH }

func (d *FBDisplay) Present(frame *image.RGBA) error {
	if frame == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fd < 0 || len(d.data) == 0 {
		return fmt.Errorf("fb0 closed")
	}
	stride := int(d.finfo.LineLength)
	frameBytes := stride * int(d.vinfo.Yres)
	backIdx := 0
	if d.doubleBuf {
		backIdx = 1 - d.frontIdx
	}
	offset := backIdx * frameBytes
	if offset+frameBytes > len(d.data) {
		offset = 0
		backIdx = 0
	}
	BlitRotatedRGBA(frame, d.data[offset:offset+frameBytes], stride, d.rotDeg, d.mirror, FormatXRGB8888, nil)
	if d.doubleBuf {
		v := d.vinfo
		v.Yoffset = uint32(backIdx) * v.Yres
		_ = ioctlPtr(d.fd, fbioPanDisplay, unsafe.Pointer(&v))
		d.frontIdx = backIdx
	}
	return nil
}

func (d *FBDisplay) SetBacklight(percent int) error {
	if d.backlight != nil {
		return d.backlight.Set(percent)
	}
	return nil
}

func (d *FBDisplay) Backlight() int {
	if d.backlight != nil {
		return d.backlight.Get()
	}
	return 80
}

func (d *FBDisplay) BackendName() string {
	return fmt.Sprintf("ax_vo+fb0(%dx%d@32bpp,db=%v)", d.vinfo.Xres, d.vinfo.Yres, d.doubleBuf)
}

func (d *FBDisplay) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.data != nil {
		_ = syscall.Munmap(d.data)
		d.data = nil
	}
	if d.fd >= 0 {
		_ = syscall.Close(d.fd)
		d.fd = -1
	}
	if d.axvoBound {
		axvoClose()
		d.axvoBound = false
	}
	return nil
}

// Open opens the best available hardware Display.
func Open(opts Options) (Display, BoardConfig, int, error) {
	cfg := LoadBoardConfig(opts.BoardPath)
	rot := ResolveRotation(opts.RotateDeg, cfg)
	dispMirror := ResolveDisplayMirror(opts.Mirror, cfg)
	mode := opts.Mode
	if mode == "" {
		mode = "auto"
	}
	bl := NewPWMBacklight(cfg.MaxBacklightPct)

	if mode == "axvo" || mode == "auto" {
		vo, voErr := NewAXVOVideoDisplay(rot, dispMirror, bl)
		if voErr == nil {
			return vo, cfg, rot, nil
		}
		if mode == "axvo" {
			return nil, cfg, rot, voErr
		}
	}
	if mode == "drm" {
		d, err := NewDRMDisplay(rot, dispMirror, bl)
		if err != nil {
			return nil, cfg, rot, err
		}
		return d, cfg, rot, nil
	}
	if mode == "auto" || mode == "fb0" {
		fb, err := NewFBDisplay("/dev/fb0", rot, dispMirror, bl)
		if err == nil {
			return fb, cfg, rot, nil
		}
		if mode == "fb0" {
			return nil, cfg, rot, err
		}
		if mode == "auto" {
			if d, derr := NewDRMDisplay(rot, dispMirror, bl); derr == nil {
				return d, cfg, rot, nil
			}
			return nil, cfg, rot, err
		}
	}
	return nil, cfg, rot, fmt.Errorf("no usable hardware display backend (tried mode=%s)", mode)
}
