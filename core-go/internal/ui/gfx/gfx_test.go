package gfx

import (
	"bytes"
	"image"
	"image/jpeg"
	"testing"
)

func TestQRCodeAndBlit(t *testing.T) {
	img := NewCanvas()
	if !DrawQRCode(img, image.Rect(10, 10, 160, 160), "http://192.0.2.10:8080/") {
		t.Fatal("DrawQRCode failed")
	}
	mat, ok := EncodeQR("https://openbmb.cn")
	if !ok || len(mat) < 21 {
		t.Fatalf("unexpected QR matrix: ok=%v size=%d", ok, len(mat))
	}

	// Test JPEG encode + BlitJPEG aspect-fit
	src := image.NewRGBA(image.Rect(0, 0, 160, 90))
	FillRect(src, src.Bounds(), AccentTeal)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, src, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	fit, err := BlitJPEG(img, image.Rect(20, 180, 340, 420), buf.Bytes())
	if err != nil {
		t.Fatalf("BlitJPEG failed: %v", err)
	}
	if fit.Dx() != 320 || fit.Dy() != 180 {
		t.Fatalf("expected 16:9 fitted 320x180 rect, got %v", fit)
	}
}

func TestFontCacheWrapAndHits(t *testing.T) {
	fc := NewFontCache("")
	defer fc.Close()
	img := NewCanvas()
	var hits []HitRegion
	DrawTopBar(img, fc, TopBarState{Online: true, ActiveModel: "MiniCPM-V-4.7", RunState: "running"}, &hits)
	DrawBottomTabs(img, fc, 1, true, &hits)
	if len(hits) < 6 {
		t.Fatalf("expected topbar + 4 tabs hits, got %d", len(hits))
	}
	if m, ok := MatchHit(hits, 550, 24); !ok || m.Action != "toggle_estop" {
		t.Fatalf("expected toggle_estop hit, got %+v ok=%v", m, ok)
	}
	lines := fc.WrapText("这是一段中文和English混排的长句子，用于验证字体缓存和自动折行是否正常工作。", FontSM, 120, 3)
	if len(lines) < 2 || len(lines) > 3 {
		t.Fatalf("unexpected wrapped lines count %d: %v", len(lines), lines)
	}
}

func TestClippedRenderingWrapTruncationAndTail(t *testing.T) {
	fc := NewFontCache("")
	defer fc.Close()

	// 1. DrawTextClipped must not write a single pixel outside clip rect.
	img := NewCanvas()
	clip := image.Rect(100, 100, 180, 140)
	fc.DrawTextClipped(img, clip, 80, 95, "ABCDEFGHIJKLMNOPQRSTUVWX", FontMD, White)
	bg := BGPrimary
	for y := 0; y < ScreenH; y++ {
		for x := 0; x < ScreenW; x++ {
			if image.Pt(x, y).In(clip) {
				continue
			}
			c := img.RGBAAt(x, y)
			if c != bg {
				t.Fatalf("pixel leaked outside clip at (%d,%d): got %+v, want %+v", x, y, c, bg)
			}
		}
	}

	// 2. WrapTextInfo sets truncated=true with ellipsis when exceeding maxLines, and never exceeds maxWidth.
	longText := "https://api.modelbest.cn/v1/audio/speech/extra-long-url-segment-1234567890-abcdefg 一二三四五六七八九十"
	lines, trunc := fc.WrapTextInfo(longText, FontSM, 150, 2)
	if !trunc || len(lines) != 2 {
		t.Fatalf("expected truncated=true and 2 lines, got trunc=%v len=%d lines=%v", trunc, len(lines), lines)
	}
	for i, l := range lines {
		w, _ := fc.MeasureText(l, FontSM)
		if w > 150 {
			t.Fatalf("line %d exceeded maxWidth 150: w=%d (%q)", i, w, l)
		}
	}

	// 3. TruncateTailText preserves trailing cursor within maxWidth.
	tail := fc.TruncateTailText("abcdefghijklmnopqrstuvwxyz_末尾输入|", FontMD, 110)
	if w, _ := fc.MeasureText(tail, FontMD); w > 110 {
		t.Fatalf("TruncateTailText exceeded maxWidth 110: w=%d (%q)", w, tail)
	}
	if len(tail) == 0 || tail[len(tail)-1] != '|' {
		t.Fatalf("expected trailing cursor preserved, got %q", tail)
	}
}
