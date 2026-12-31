package display

import (
	"image"
	"image/color"
	"testing"
)

func TestCoordinateRoundTrip(t *testing.T) {
	for _, rot := range []int{90, 270} {
		for _, mirror := range []bool{false, true} {
			pts := [][2]int{
				{0, 0},
				{LogicalW - 1, 0},
				{0, LogicalH - 1},
				{LogicalW - 1, LogicalH - 1},
				{320, 240},
				{123, 411},
			}
			for _, pt := range pts {
				px, py := LogicalToPhysical(pt[0], pt[1], rot, mirror)
				if px < 0 || px >= PanelW || py < 0 || py >= PanelH {
					t.Fatalf("rot=%d mirror=%v logical=%v -> physical out of bounds (%d,%d)", rot, mirror, pt, px, py)
				}
				lx, ly := PhysicalToLogical(px, py, rot, mirror)
				if lx != pt[0] || ly != pt[1] {
					t.Fatalf("rot=%d mirror=%v roundtrip mismatch: start=%v -> phys=(%d,%d) -> back=(%d,%d)",
						rot, mirror, pt, px, py, lx, ly)
				}
			}
		}
	}
}

func TestMaixCAM2Corners(t *testing.T) {
	// Display uses rot=90, dispMirror=true when /boot/board has disp_flip=1, disp_mirror=0.
	displayCorners := []struct {
		lx, ly int
		px, py int
	}{
		{0, 0, 0, 0},
		{LogicalW - 1, 0, 0, PanelH - 1},
		{0, LogicalH - 1, PanelW - 1, 0},
		{LogicalW - 1, LogicalH - 1, PanelW - 1, PanelH - 1},
	}
	for _, c := range displayCorners {
		px, py := LogicalToPhysical(c.lx, c.ly, 90, true)
		if px != c.px || py != c.py {
			t.Fatalf("display corner (%d,%d) = (%d,%d), want (%d,%d)", c.lx, c.ly, px, py, c.px, c.py)
		}
	}

	// TouchScreen_MaixCam2::_read maps raw (px_t, py_t) using rot=90, mirror=false (no disp_flip).
	touchCorners := []struct {
		rx, ry int
		lx, ly int
	}{
		{PanelW - 1, 0, 0, 0},
		{PanelW - 1, PanelH - 1, LogicalW - 1, 0},
		{0, 0, 0, LogicalH - 1},
		{0, PanelH - 1, LogicalW - 1, LogicalH - 1},
	}
	for _, c := range touchCorners {
		lx, ly := PhysicalToLogical(c.rx, c.ry, 90, false)
		if lx != c.lx || ly != c.ly {
			t.Fatalf("touch corner raw(%d,%d) = (%d,%d), want (%d,%d)", c.rx, c.ry, lx, ly, c.lx, c.ly)
		}
	}
}

func TestBlitRotatedRGBA(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, LogicalW, LogicalH))
	src.SetRGBA(10, 20, color.RGBA{R: 0xAA, G: 0xBB, B: 0xCC, A: 0xFF})

	dst := make([]byte, PanelW*PanelH*4)
	BlitRotatedRGBA(src, dst, PanelW*4, 90, true, FormatXRGB8888, nil)

	px, py := LogicalToPhysical(10, 20, 90, true)
	off := py*PanelW*4 + px*4
	if dst[off+0] != 0xCC || dst[off+1] != 0xBB || dst[off+2] != 0xAA || dst[off+3] != 0xFF {
		t.Fatalf("unexpected BGRA pixel at (%d,%d): %v", px, py, dst[off:off+4])
	}
}

func TestBlitRotatedNV12(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, LogicalW, LogicalH))
	fillBlock := func(x0, y0, w, h int, c color.RGBA) {
		for y := y0; y < y0+h; y++ {
			for x := x0; x < x0+w; x++ {
				src.SetRGBA(x, y, c)
			}
		}
	}
	// Black background
	fillBlock(0, 0, LogicalW, LogicalH, color.RGBA{R: 0, G: 0, B: 0, A: 255})
	// Top-left white square
	fillBlock(0, 0, 16, 16, color.RGBA{R: 255, G: 255, B: 255, A: 255})
	// Top-right pure red block (lx=600..616, ly=20..36) -> phys px=20..36, py=600..616
	fillBlock(600, 20, 16, 16, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	// Bottom-left pure green block (lx=20..36, ly=400..416) -> phys px=400..416, py=20..36
	fillBlock(20, 400, 16, 16, color.RGBA{R: 0, G: 255, B: 0, A: 255})
	// Pure blue block (lx=300..316, ly=200..216) -> phys px=200..216, py=300..316
	fillBlock(300, 200, 16, 16, color.RGBA{R: 0, G: 0, B: 255, A: 255})

	yPlane := make([]byte, PanelW*PanelH)
	uvPlane := make([]byte, PanelW*(PanelH/2))
	BlitRotatedNV12(src, yPlane, uvPlane, PanelW, PanelW, 90, true)

	checkYUV := func(name string, lx, ly int, wantY, wantU, wantV byte) {
		t.Helper()
		px, py := LogicalToPhysical(lx, ly, 90, true)
		y := yPlane[py*PanelW+px]
		uvOff := (py/2)*PanelW + (px &^ 1)
		u := uvPlane[uvOff]
		v := uvPlane[uvOff+1]
		abs := func(a, b byte) int {
			if a > b {
				return int(a - b)
			}
			return int(b - a)
		}
		if abs(y, wantY) > 2 || abs(u, wantU) > 2 || abs(v, wantV) > 2 {
			t.Fatalf("%s at logical(%d,%d)->phys(%d,%d): got YUV=(%d,%d,%d), want ~(%d,%d,%d)",
				name, lx, ly, px, py, y, u, v, wantY, wantU, wantV)
		}
	}

	checkYUV("white", 4, 4, 235, 128, 128)
	checkYUV("red", 604, 24, 82, 90, 240)
	checkYUV("green", 24, 404, 145, 54, 34)
	checkYUV("blue", 304, 204, 41, 240, 110)
	checkYUV("black", 500, 400, 16, 128, 128)
}

func TestResolveRotationFromBoard(t *testing.T) {
	cfg := DefaultBoardConfig()
	if r := ResolveRotation(-1, cfg); r != 90 {
		t.Fatalf("expected 90 when disp_flip=true, got %d", r)
	}
	cfg.DispFlip = false
	if r := ResolveRotation(-1, cfg); r != 90 {
		t.Fatalf("expected 90 when disp_flip=false, got %d", r)
	}
	if r := ResolveRotation(270, cfg); r != 270 {
		t.Fatalf("expected explicit 270, got %d", r)
	}
}

func TestResolveDisplayMirror(t *testing.T) {
	cfg := DefaultBoardConfig() // DispFlip=true, DispMirror=false
	if !ResolveDisplayMirror(false, cfg) {
		t.Fatalf("expected mirror=true for MaixCAM2 disp_flip=1, disp_mirror=0")
	}
	if ResolveDisplayMirror(true, cfg) {
		t.Fatalf("expected explicit mirror=true to XOR with board mirror")
	}
	cfg.DispMirror = true
	if ResolveDisplayMirror(false, cfg) {
		t.Fatalf("expected mirror=false when disp_flip=1 and disp_mirror=1")
	}
	cfg.DispFlip = false
	cfg.DispMirror = false
	if ResolveDisplayMirror(false, cfg) {
		t.Fatalf("expected mirror=false when disp_flip=0 and disp_mirror=0")
	}
}
