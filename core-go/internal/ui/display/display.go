package display

import (
	"image"
	"os"
	"strconv"
	"strings"
)

const (
	LogicalW = 640
	LogicalH = 480
	PanelW   = 480
	PanelH   = 640
)

// PixelFormat describes the target hardware pixel packing in little-endian memory.
type PixelFormat int

const (
	FormatXRGB8888 PixelFormat = iota // B, G, R, X (DRM AR24 / XR24, or fb0 check)
	FormatRGB888                      // B, G, R (DRM RG24) or custom offset
	FormatRGB565                      // 16-bit 5-6-5
	FormatFBVar                       // Custom bitfield offsets from fb_var_screeninfo
)

// FBLayout holds explicit bitfield offsets from Linux fb_var_screeninfo.
type FBLayout struct {
	BPP  int
	ROff uint32
	GOff uint32
	BOff uint32
	AOff uint32
}

// BoardConfig captures MaixCAM2 /boot/board parameters.
type BoardConfig struct {
	ID               string
	Panel            string
	DispFlip         bool
	DispMirror       bool
	MaxBacklightPct  int
	KeyDevice        string
}

// DefaultBoardConfig returns standard MaixCAM2 panel configuration.
func DefaultBoardConfig() BoardConfig {
	return BoardConfig{
		ID:              "maixcam2",
		Panel:           "st7701_lct024bsi20",
		DispFlip:        true,
		DispMirror:      false,
		MaxBacklightPct: 95,
		KeyDevice:       "/dev/input/event0",
	}
}

// LoadBoardConfig reads key=value pairs from /boot/board when available.
func LoadBoardConfig(path string) BoardConfig {
	cfg := DefaultBoardConfig()
	if strings.TrimSpace(path) == "" {
		path = "/boot/board"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "id":
			cfg.ID = v
		case "panel":
			cfg.Panel = v
		case "disp_flip":
			cfg.DispFlip = v == "1" || strings.EqualFold(v, "true")
		case "disp_mirror":
			cfg.DispMirror = v == "1" || strings.EqualFold(v, "true")
		case "disp_max_backlight":
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 100 {
				cfg.MaxBacklightPct = n
			}
		case "key_devices":
			cfg.KeyDevice = v
		}
	}
	return cfg
}

// Display abstracts the 640x480 touchscreen display output and backlight.
type Display interface {
	Size() (int, int)
	Present(frame *image.RGBA) error
	SetBacklight(percent int) error
	Backlight() int
	BackendName() string
	Close() error
}

// Options configures Display initialization.
type Options struct {
	Mode       string // auto | axvo | drm | fb0
	RotateDeg  int    // -1 for board auto, or 0, 90, 180, 270
	Mirror     bool
	BoardPath  string
}

// ResolveRotation chooses the landscape->portrait rotation degree matching the panel.
// Physical MaixCAM2 panel is 480x640; UI canvas is 640x480.
// DisplayAx/TouchScreen_MaixCam2 use rotate=90 and handle disp_flip via display mirroring.
func ResolveRotation(explicit int, cfg BoardConfig) int {
	if explicit == 0 || explicit == 90 || explicit == 180 || explicit == 270 {
		return explicit
	}
	return 90
}

// ResolveDisplayMirror returns whether horizontal mirroring on the portrait 480x640 plane
// should be enabled for display output (combining /boot/board disp_flip and disp_mirror
// with any explicit caller override).
func ResolveDisplayMirror(explicitMirror bool, cfg BoardConfig) bool {
	boardMirror := cfg.DispFlip != cfg.DispMirror
	return explicitMirror != boardMirror
}

// LogicalToPhysical maps logical (0..639, 0..479) into physical (0..479, 0..639).
func LogicalToPhysical(lx, ly, rotDeg int, mirror bool) (px, py int) {
	switch rotDeg {
	case 90:
		px = (PanelW - 1) - ly
		py = lx
	case 270:
		px = ly
		py = (PanelH - 1) - lx
	default:
		// Fallback clamp
		px = lx * PanelW / LogicalW
		py = ly * PanelH / LogicalH
	}
	if mirror {
		px = (PanelW - 1) - px
	}
	return px, py
}

// PhysicalToLogical maps raw panel touch coordinates (0..479, 0..639) to logical (0..639, 0..479).
func PhysicalToLogical(px, py, rotDeg int, mirror bool) (lx, ly int) {
	if px < 0 {
		px = 0
	} else if px >= PanelW {
		px = PanelW - 1
	}
	if py < 0 {
		py = 0
	} else if py >= PanelH {
		py = PanelH - 1
	}
	if mirror {
		px = (PanelW - 1) - px
	}
	switch rotDeg {
	case 90:
		lx = py
		ly = (PanelW - 1) - px
	case 270:
		lx = (PanelH - 1) - py
		ly = px
	default:
		lx = px * LogicalW / PanelW
		ly = py * LogicalH / PanelH
	}
	if lx < 0 {
		lx = 0
	} else if lx >= LogicalW {
		lx = LogicalW - 1
	}
	if ly < 0 {
		ly = 0
	} else if ly >= LogicalH {
		ly = LogicalH - 1
	}
	return lx, ly
}

// BlitRotatedRGBA transforms a 640x480 image.RGBA into a 480x640 destination framebuffer slice.
func BlitRotatedRGBA(src *image.RGBA, dst []byte, dstStride int, rotDeg int, mirror bool, fmt PixelFormat, fb *FBLayout) {
	if src == nil {
		return
	}
	pix := src.Pix
	srcStride := src.Stride
	bounds := src.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()
	if w > LogicalW {
		w = LogicalW
	}
	if h > LogicalH {
		h = LogicalH
	}

	switch fmt {
	case FormatXRGB8888:
		for ly := 0; ly < h; ly++ {
			sRow := ly * srcStride
			for lx := 0; lx < w; lx++ {
				si := sRow + lx*4
				r, g, b := pix[si], pix[si+1], pix[si+2]
				px, py := LogicalToPhysical(lx, ly, rotDeg, mirror)
				di := py*dstStride + px*4
				dst[di+0] = b
				dst[di+1] = g
				dst[di+2] = r
				dst[di+3] = 0xFF
			}
		}
	case FormatRGB888:
		for ly := 0; ly < h; ly++ {
			sRow := ly * srcStride
			for lx := 0; lx < w; lx++ {
				si := sRow + lx*4
				r, g, b := pix[si], pix[si+1], pix[si+2]
				px, py := LogicalToPhysical(lx, ly, rotDeg, mirror)
				di := py*dstStride + px*3
				dst[di+0] = b
				dst[di+1] = g
				dst[di+2] = r
			}
		}
	case FormatRGB565:
		for ly := 0; ly < h; ly++ {
			sRow := ly * srcStride
			for lx := 0; lx < w; lx++ {
				si := sRow + lx*4
				r, g, b := uint16(pix[si]), uint16(pix[si+1]), uint16(pix[si+2])
				v := ((r >> 3) << 11) | ((g >> 2) << 5) | (b >> 3)
				px, py := LogicalToPhysical(lx, ly, rotDeg, mirror)
				di := py*dstStride + px*2
				dst[di+0] = byte(v)
				dst[di+1] = byte(v >> 8)
			}
		}
	case FormatFBVar:
		if fb == nil {
			return
		}
		rShift := fb.ROff
		gShift := fb.GOff
		bShift := fb.BOff
		aShift := fb.AOff
		for ly := 0; ly < h; ly++ {
			sRow := ly * srcStride
			for lx := 0; lx < w; lx++ {
				si := sRow + lx*4
				v := (uint32(pix[si]) << rShift) |
					(uint32(pix[si+1]) << gShift) |
					(uint32(pix[si+2]) << bShift) |
					(uint32(0xFF) << aShift)
				px, py := LogicalToPhysical(lx, ly, rotDeg, mirror)
				di := py*dstStride + px*4
				dst[di+0] = byte(v)
				dst[di+1] = byte(v >> 8)
				dst[di+2] = byte(v >> 16)
				dst[di+3] = byte(v >> 24)
			}
		}
	}
}

// BlitRotatedNV12 converts and rotates/mirrors a 640x480 image.RGBA canvas into
// a 480x640 NV12 (YUV420 semi-planar, BT.601 limited range) frame matching AX_VO V0.
func BlitRotatedNV12(src *image.RGBA, yPlane, uvPlane []byte, yStride, uvStride, rotDeg int, mirror bool) {
	if src == nil || len(yPlane) < PanelH*yStride || len(uvPlane) < (PanelH/2)*uvStride {
		return
	}
	pix := src.Pix
	srcStride := src.Stride
	bounds := src.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()

	// Helper to read RGBA at clamped logical coordinate (lx, ly).
	sampleRGB := func(px, py int) (int, int, int) {
		lx, ly := PhysicalToLogical(px, py, rotDeg, mirror)
		if lx >= w {
			lx = w - 1
		}
		if ly >= h {
			ly = h - 1
		}
		si := ly*srcStride + lx*4
		return int(pix[si]), int(pix[si+1]), int(pix[si+2])
	}

	// Fast path for MaixCAM2 landscape->portrait (rot=90, mirror=true => lx=py, ly=px).
	if rotDeg == 90 && mirror && w >= LogicalW && h >= LogicalH {
		for py := 0; py < PanelH; py += 2 {
			yRow0 := yPlane[py*yStride:]
			yRow1 := yPlane[(py+1)*yStride:]
			uvRow := uvPlane[(py>>1)*uvStride:]
			sCol0 := py * 4
			sCol1 := (py + 1) * 4
			for px := 0; px < PanelW; px += 2 {
				si00 := px*srcStride + sCol0
				si10 := px*srcStride + sCol1
				si01 := (px+1)*srcStride + sCol0
				si11 := (px+1)*srcStride + sCol1

				r00, g00, b00 := int(pix[si00]), int(pix[si00+1]), int(pix[si00+2])
				r10, g10, b10 := int(pix[si10]), int(pix[si10+1]), int(pix[si10+2])
				r01, g01, b01 := int(pix[si01]), int(pix[si01+1]), int(pix[si01+2])
				r11, g11, b11 := int(pix[si11]), int(pix[si11+1]), int(pix[si11+2])

				yRow0[px] = rgbToY601(r00, g00, b00)
				yRow0[px+1] = rgbToY601(r01, g01, b01)
				yRow1[px] = rgbToY601(r10, g10, b10)
				yRow1[px+1] = rgbToY601(r11, g11, b11)

				ra := (r00 + r01 + r10 + r11 + 2) >> 2
				ga := (g00 + g01 + g10 + g11 + 2) >> 2
				ba := (b00 + b01 + b10 + b11 + 2) >> 2
				u, v := rgbToUV601(ra, ga, ba)
				uvRow[px] = u
				uvRow[px+1] = v
			}
		}
		return
	}

	for py := 0; py < PanelH; py += 2 {
		yRow0 := yPlane[py*yStride:]
		yRow1 := yPlane[(py+1)*yStride:]
		uvRow := uvPlane[(py>>1)*uvStride:]
		for px := 0; px < PanelW; px += 2 {
			r00, g00, b00 := sampleRGB(px, py)
			r01, g01, b01 := sampleRGB(px+1, py)
			r10, g10, b10 := sampleRGB(px, py+1)
			r11, g11, b11 := sampleRGB(px+1, py+1)

			yRow0[px] = rgbToY601(r00, g00, b00)
			yRow0[px+1] = rgbToY601(r01, g01, b01)
			yRow1[px] = rgbToY601(r10, g10, b10)
			yRow1[px+1] = rgbToY601(r11, g11, b11)

			ra := (r00 + r01 + r10 + r11 + 2) >> 2
			ga := (g00 + g01 + g10 + g11 + 2) >> 2
			ba := (b00 + b01 + b10 + b11 + 2) >> 2
			u, v := rgbToUV601(ra, ga, ba)
			uvRow[px] = u
			uvRow[px+1] = v
		}
	}
}

func rgbToY601(r, g, b int) byte {
	y := ((66*r + 129*g + 25*b + 128) >> 8) + 16
	if y < 0 {
		return 0
	}
	if y > 255 {
		return 255
	}
	return byte(y)
}

func rgbToUV601(r, g, b int) (byte, byte) {
	u := ((-38*r - 74*g + 112*b + 128) >> 8) + 128
	v := ((112*r - 94*g - 18*b + 128) >> 8) + 128
	if u < 0 {
		u = 0
	} else if u > 255 {
		u = 255
	}
	if v < 0 {
		v = 0
	} else if v > 255 {
		v = 255
	}
	return byte(u), byte(v)
}
