package gud

import (
	"bytes"
	"errors"
	"image/color"
	"sync"
	"testing"
	"time"
)

func TestLZ4RoundTripAndErrors(t *testing.T) {
	inputs := [][]byte{
		{},
		[]byte("short"),
		bytes.Repeat([]byte{0xAB}, 1000),
		bytes.Repeat([]byte("PineaCAM-GUD-Pattern-0123456789!"), 64),
	}

	// Add a long incompressible literal run (>300 bytes) followed by a repeated tail.
	longMixed := make([]byte, 700)
	for i := 0; i < 350; i++ {
		longMixed[i] = byte((i*37 + i/7) & 0xFF)
	}
	copy(longMixed[350:], bytes.Repeat([]byte{0x5A, 0xA5, 0x3C, 0xC3}, 87))
	inputs = append(inputs, longMixed)

	for i, src := range inputs {
		comp := CompressLZ4Block(src)
		dst := make([]byte, len(src))
		n, err := DecompressLZ4Block(comp, dst)
		if err != nil {
			t.Fatalf("case %d: DecompressLZ4Block failed: %v", i, err)
		}
		if n != len(src) {
			t.Fatalf("case %d: decompressed len = %d, want %d", i, n, len(src))
		}
		if !bytes.Equal(dst, src) {
			t.Fatalf("case %d: decompressed payload mismatch", i)
		}
	}

	// Invalid offset (0) and truncated block must fail cleanly.
	if _, err := DecompressLZ4Block([]byte{0x10, 0xAA, 0x00, 0x00}, make([]byte, 16)); err == nil {
		t.Fatalf("expected error for zero LZ4 offset")
	}
	if _, err := DecompressLZ4Block([]byte{0x50, 0xAA}, make([]byte, 16)); err == nil {
		t.Fatalf("expected error for truncated literal run")
	}
	if _, err := DecompressLZ4Block(CompressLZ4Block(bytes.Repeat([]byte{1}, 64)), make([]byte, 8)); err == nil {
		t.Fatalf("expected error when destination buffer is too small")
	}
}

func TestFramebufferPixelFidelity(t *testing.T) {
	t.Run("RGB565_LZ4_DirtyRect", func(t *testing.T) {
		fb := NewFramebuffer(16, 16, 80, "ffs")
		fb.SetEncodeInterval(0)
		// Pure Red (0xF800), Pure Green (0x07E0), Pure Blue (0x001F), White (0xFFFF)
		raw := []byte{
			0x00, 0xF8,
			0xE0, 0x07,
			0x1F, 0x00,
			0xFF, 0xFF,
		}
		comp := CompressLZ4Block(raw)
		err := fb.ApplyBuffer(SetBufferReq{
			X:                4,
			Y:                5,
			Width:            2,
			Height:           2,
			Length:           uint32(len(raw)),
			Compression:      GUD_COMPRESSION_LZ4,
			CompressedLength: uint32(len(comp)),
		}, comp)
		if err != nil {
			t.Fatalf("ApplyBuffer failed: %v", err)
		}

		assertPixel(t, fb, 4, 5, color.RGBA{255, 0, 0, 255})
		assertPixel(t, fb, 5, 5, color.RGBA{0, 255, 0, 255})
		assertPixel(t, fb, 4, 6, color.RGBA{0, 0, 255, 255})
		assertPixel(t, fb, 5, 6, color.RGBA{255, 255, 255, 255})
		assertPixel(t, fb, 0, 0, color.RGBA{0, 0, 0, 255})
	})

	t.Run("RGB888", func(t *testing.T) {
		fb := NewFramebuffer(8, 8, 80, "ffs")
		if err := fb.SetMode(8, 8, GUD_PIXEL_FORMAT_RGB888); err != nil {
			t.Fatalf("SetMode failed: %v", err)
		}
		// DRM RGB888 is little-endian [B, G, R].
		raw := []byte{
			0x10, 0x20, 0x30,
			0xAA, 0xBB, 0xCC,
		}
		err := fb.ApplyBuffer(SetBufferReq{
			X:      1,
			Y:      2,
			Width:  2,
			Height: 1,
			Length: uint32(len(raw)),
		}, raw)
		if err != nil {
			t.Fatalf("ApplyBuffer failed: %v", err)
		}
		assertPixel(t, fb, 1, 2, color.RGBA{0x30, 0x20, 0x10, 255})
		assertPixel(t, fb, 2, 2, color.RGBA{0xCC, 0xBB, 0xAA, 255})
	})

	t.Run("XRGB8888", func(t *testing.T) {
		fb := NewFramebuffer(8, 8, 80, "ffs")
		if err := fb.SetMode(8, 8, GUD_PIXEL_FORMAT_XRGB8888); err != nil {
			t.Fatalf("SetMode failed: %v", err)
		}
		// DRM XRGB8888 is little-endian [B, G, R, X].
		raw := []byte{
			0x44, 0x55, 0x66, 0x00,
			0x11, 0x22, 0x33, 0x7F,
		}
		err := fb.ApplyBuffer(SetBufferReq{
			X:      3,
			Y:      4,
			Width:  1,
			Height: 2,
			Length: uint32(len(raw)),
		}, raw)
		if err != nil {
			t.Fatalf("ApplyBuffer failed: %v", err)
		}
		assertPixel(t, fb, 3, 4, color.RGBA{0x66, 0x55, 0x44, 255})
		assertPixel(t, fb, 3, 5, color.RGBA{0x33, 0x22, 0x11, 255})
	})
}

func TestFramebufferRejectsOutOfBoundsAndOverflow(t *testing.T) {
	fb := NewFramebuffer(64, 64, 75, "ffs")
	payload := make([]byte, 256)

	badReqs := []SetBufferReq{
		{X: 0, Y: 0, Width: 0, Height: 4, Length: 0},
		{X: 60, Y: 0, Width: 8, Height: 2, Length: 32},
		{X: 0, Y: 60, Width: 2, Height: 8, Length: 32},
		{X: 0xFFFFFFFF, Y: 0, Width: 2, Height: 2, Length: 8},
		{X: 0, Y: 0xFFFFFFFF, Width: 2, Height: 2, Length: 8},
		{X: 0, Y: 0, Width: 4, Height: 4, Length: 999},
		{X: 0, Y: 0, Width: 4, Height: 4, Length: 32, Compression: 0x02, CompressedLength: 8},
	}
	for i, req := range badReqs {
		if err := fb.ApplyBuffer(req, payload); err == nil {
			t.Errorf("case %d: expected error for invalid rect %+v", i, req)
		}
	}
}

func TestFramebufferConcurrency(t *testing.T) {
	fb := NewFramebuffer(128, 72, 70, "ffs")
	fb.SetConnected(true)
	fb.SetEncodeInterval(5 * time.Millisecond)

	raw := bytes.Repeat([]byte{0x1F, 0x00}, 32*16)
	comp := CompressLZ4Block(raw)

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				_ = fb.ApplyBuffer(SetBufferReq{
					X:                uint32((id * 16) % 96),
					Y:                uint32((i * 2) % 56),
					Width:            32,
					Height:           16,
					Length:           uint32(len(raw)),
					Compression:      GUD_COMPRESSION_LZ4,
					CompressedLength: uint32(len(comp)),
				}, comp)
				_, _ = fb.FrameJPEG()
				_ = fb.Status()
				_, _ = fb.PixelAt(10, 10)
			}
		}(g)
	}
	wg.Wait()

	st := fb.Status()
	if st.Frames != 120 {
		t.Fatalf("frames = %d, want 120", st.Frames)
	}
}

func TestFramebufferEpochAndBaselineLifecycle(t *testing.T) {
	fb := NewFramebuffer(16, 16, 80, "ffs")
	fb.SetEncodeInterval(0)

	if st := fb.Status(); st.Connected || st.ConnectionEpoch != 0 || st.BaselineComplete {
		t.Fatalf("unexpected initial status: %+v", st)
	}
	if _, err := fb.FrameJPEG(); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("expected ErrDisconnected before connect, got %v", err)
	}

	fb.SetConnected(true)
	if st := fb.Status(); !st.Connected || st.ConnectionEpoch != 1 || st.BaselineComplete {
		t.Fatalf("unexpected status after connect: %+v", st)
	}
	if _, err := fb.FrameJPEG(); !errors.Is(err, ErrBaselineIncomplete) {
		t.Fatalf("expected ErrBaselineIncomplete after connect, got %v", err)
	}

	// Partial update must NOT mark BaselineComplete.
	partial := bytes.Repeat([]byte{0x00, 0xF8}, 4*4)
	if err := fb.ApplyBuffer(SetBufferReq{
		X: 1, Y: 1, Width: 4, Height: 4, Length: uint32(len(partial)),
	}, partial); err != nil {
		t.Fatalf("partial ApplyBuffer failed: %v", err)
	}
	if fb.Status().BaselineComplete {
		t.Fatalf("BaselineComplete must stay false after partial dirty rect")
	}
	if _, err := fb.FrameJPEG(); !errors.Is(err, ErrBaselineIncomplete) {
		t.Fatalf("expected ErrBaselineIncomplete after partial rect, got %v", err)
	}

	// Full-frame update covering (0, 0, width, height) completes baseline.
	full := bytes.Repeat([]byte{0xE0, 0x07}, 16*16)
	if err := fb.ApplyBuffer(SetBufferReq{
		X: 0, Y: 0, Width: 16, Height: 16, Length: uint32(len(full)),
	}, full); err != nil {
		t.Fatalf("full ApplyBuffer failed: %v", err)
	}
	snap, err := fb.FrameJPEG()
	if err != nil {
		t.Fatalf("FrameJPEG after full frame failed: %v", err)
	}
	if snap.ConnectionEpoch != 1 || !snap.BaselineComplete || snap.Width != 16 || snap.Height != 16 {
		t.Fatalf("unexpected snapshot metadata: %+v", snap)
	}

	// Mode commit increments ConnectionEpoch and resets BaselineComplete.
	if err := fb.SetMode(32, 24, GUD_PIXEL_FORMAT_RGB565); err != nil {
		t.Fatalf("SetMode failed: %v", err)
	}
	if st := fb.Status(); st.ConnectionEpoch != 2 || st.BaselineComplete || st.FrameSeq != 0 {
		t.Fatalf("unexpected status after SetMode: %+v", st)
	}
	if _, err := fb.FrameJPEG(); !errors.Is(err, ErrBaselineIncomplete) {
		t.Fatalf("expected ErrBaselineIncomplete after SetMode, got %v", err)
	}

	full32 := bytes.Repeat([]byte{0x1F, 0x00}, 32*24)
	if err := fb.ApplyBuffer(SetBufferReq{
		X: 0, Y: 0, Width: 32, Height: 24, Length: uint32(len(full32)),
	}, full32); err != nil {
		t.Fatalf("full 32x24 ApplyBuffer failed: %v", err)
	}
	if snap, err := fb.FrameJPEG(); err != nil || snap.ConnectionEpoch != 2 || snap.Width != 32 {
		t.Fatalf("expected 32x24 snapshot at epoch 2, got snap=%+v err=%v", snap, err)
	}

	// Disconnect increments ConnectionEpoch, clears BaselineComplete, and rejects stale frames.
	fb.SetConnected(false)
	if st := fb.Status(); st.Connected || st.ConnectionEpoch != 3 || st.BaselineComplete {
		t.Fatalf("unexpected status after disconnect: %+v", st)
	}
	if _, err := fb.FrameJPEG(); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("expected ErrDisconnected after disconnect, got %v", err)
	}

	// Reconnect bumps epoch again and still requires fresh full baseline.
	fb.SetConnected(true)
	if st := fb.Status(); !st.Connected || st.ConnectionEpoch != 4 || st.BaselineComplete {
		t.Fatalf("unexpected status after reconnect: %+v", st)
	}
	if _, err := fb.FrameJPEG(); !errors.Is(err, ErrBaselineIncomplete) {
		t.Fatalf("expected ErrBaselineIncomplete after reconnect, got %v", err)
	}
}

func assertPixel(t *testing.T, fb *Framebuffer, x, y int, want color.RGBA) {
	t.Helper()
	got, ok := fb.PixelAt(x, y)
	if !ok {
		t.Fatalf("PixelAt(%d,%d) out of bounds", x, y)
	}
	if got != want {
		t.Fatalf("pixel(%d,%d) = %+v, want %+v", x, y, got, want)
	}
}
