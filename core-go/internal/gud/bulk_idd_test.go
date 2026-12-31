package gud

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"testing"
)

func TestPNIBWireConstantsAndCodecs(t *testing.T) {
	if PNIBMagic != 0x42494E50 {
		t.Fatalf("PNIBMagic = 0x%08x, want 0x42494E50", PNIBMagic)
	}
	if PNIBHeaderSize != 32 || PNIBDescriptorSize != 32 || PNIBSetModeSize != 12 || PNIBStatusSize != 16 {
		t.Fatalf("unexpected PNIB struct sizes")
	}

	hdr := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagLZ4 | PNIBFlagRGB565,
		ConnectionEpoch: 7,
		FrameSeq:        42,
		X:               0,
		Y:               0,
		W:               1280,
		H:               720,
		DisplayW:        1280,
		DisplayH:        720,
		PayloadLen:      12345,
	}
	rawHdr := hdr.Encode()
	if len(rawHdr) != PNIBHeaderSize {
		t.Fatalf("encoded header len = %d, want 32", len(rawHdr))
	}
	if string(rawHdr[0:4]) != "PNIB" {
		t.Fatalf("magic wire bytes = %q, want PNIB", string(rawHdr[0:4]))
	}
	if binary.LittleEndian.Uint32(rawHdr[8:12]) != 7 || binary.LittleEndian.Uint32(rawHdr[12:16]) != 42 {
		t.Fatalf("unexpected epoch/seq offsets in header")
	}
	if binary.LittleEndian.Uint32(rawHdr[28:32]) != 12345 {
		t.Fatalf("unexpected payload_len offset in header")
	}
	gotHdr, err := DecodePNIBFrameHeader(rawHdr)
	if err != nil || gotHdr != hdr {
		t.Fatalf("header round-trip mismatch: got %+v, err=%v", gotHdr, err)
	}
	if _, err := DecodePNIBFrameHeader(rawHdr[:PNIBHeaderSize-1]); err == nil {
		t.Fatalf("expected error for short PNIB header")
	}

	desc := PNIBDescriptor{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		MaxWidth:        1920,
		MaxHeight:       1080,
		PreferredWidth:  1280,
		PreferredHeight: 720,
		SupportedFlags:  PNIBSupportedFlags,
		MaxPayloadBytes: PNIBMaxPayloadBytes,
		ConnectionEpoch: 3,
	}
	rawDesc := desc.Encode()
	if len(rawDesc) != PNIBDescriptorSize {
		t.Fatalf("descriptor len = %d, want 32", len(rawDesc))
	}
	gotDesc, err := DecodePNIBDescriptor(rawDesc)
	if err != nil || gotDesc != desc {
		t.Fatalf("descriptor round-trip mismatch: got %+v, err=%v", gotDesc, err)
	}

	modeReq := PNIBSetModeReq{
		Width:           1920,
		Height:          1080,
		RefreshHz:       30,
		FormatFlags:     PNIBFlagRGB565,
		ConnectionEpoch: 4,
	}
	rawMode := modeReq.Encode()
	if len(rawMode) != PNIBSetModeSize {
		t.Fatalf("set_mode len = %d, want 12", len(rawMode))
	}
	gotMode, err := DecodePNIBSetModeReq(rawMode)
	if err != nil || gotMode != modeReq {
		t.Fatalf("set_mode round-trip mismatch: got %+v, err=%v", gotMode, err)
	}

	st := PNIBStatus{
		ConnectionEpoch:  4,
		LastFrameSeq:     99,
		Width:            1280,
		Height:           720,
		BaselineComplete: 1,
		StatusCode:       PNIBStatusOK,
	}
	rawSt := st.Encode()
	if len(rawSt) != PNIBStatusSize {
		t.Fatalf("status len = %d, want 16", len(rawSt))
	}
	gotSt, err := DecodePNIBStatus(rawSt)
	if err != nil || gotSt != st {
		t.Fatalf("status round-trip mismatch: got %+v, err=%v", gotSt, err)
	}
}

func TestPNIBHeaderValidation(t *testing.T) {
	valid := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagRGB565,
		ConnectionEpoch: 1,
		FrameSeq:        1,
		X:               0,
		Y:               0,
		W:               64,
		H:               48,
		DisplayW:        64,
		DisplayH:        48,
		PayloadLen:      64 * 48 * 2,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid header to pass, got %v", err)
	}

	mutate := func(fn func(*PNIBFrameHeader)) PNIBFrameHeader {
		h := valid
		fn(&h)
		return h
	}

	bad := []PNIBFrameHeader{
		mutate(func(h *PNIBFrameHeader) { h.Magic = 0x11223344 }),
		mutate(func(h *PNIBFrameHeader) { h.Version = 2 }),
		mutate(func(h *PNIBFrameHeader) { h.FrameSeq = 0 }),
		mutate(func(h *PNIBFrameHeader) { h.DisplayW = 0 }),
		mutate(func(h *PNIBFrameHeader) { h.DisplayH = PNIBMaxHeight + 1 }),
		mutate(func(h *PNIBFrameHeader) { h.Flags = PNIBFlagRGB565; h.W = 0 }),
		mutate(func(h *PNIBFrameHeader) { h.Flags = PNIBFlagRGB565; h.X = 60; h.W = 8 }),
		mutate(func(h *PNIBFrameHeader) { h.PayloadLen = 0 }),
		mutate(func(h *PNIBFrameHeader) { h.PayloadLen = PNIBMaxPayloadBytes + 1 }),
		mutate(func(h *PNIBFrameHeader) { h.Flags = 0x8000 | PNIBFlagRGB565 }),
		mutate(func(h *PNIBFrameHeader) { h.Flags = PNIBFlagJPEG | PNIBFlagRGB565 }),
		mutate(func(h *PNIBFrameHeader) { h.Flags = PNIBFlagJPEG | PNIBFlagLZ4 }),
		mutate(func(h *PNIBFrameHeader) { h.Flags = PNIBFlagRGB565 | PNIBFlagXRGB8888 }),
		mutate(func(h *PNIBFrameHeader) { h.Flags = PNIBFlagFullBaseline }),
		mutate(func(h *PNIBFrameHeader) { h.X = 1; h.W = 63 }),
	}
	for i, h := range bad {
		if err := h.Validate(); err == nil {
			t.Errorf("case %d: expected validation error for %+v", i, h)
		}
	}
}

func TestPNIBApplyRGB565AndLZ4AndBaselineGating(t *testing.T) {
	fb := NewFramebuffer(8, 8, 80, "ffs")
	fb.SetEncodeInterval(0)
	fb.SetConnected(true)

	// Dirty rect before full baseline must be rejected and leave BaselineComplete false.
	dirtyRaw := bytes.Repeat([]byte{0x00, 0xF8}, 2*2) // Red
	err := fb.ApplyPNIBFrame(PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagRGB565,
		ConnectionEpoch: 1,
		FrameSeq:        1,
		X:               2,
		Y:               2,
		W:               2,
		H:               2,
		DisplayW:        8,
		DisplayH:        8,
		PayloadLen:      uint32(len(dirtyRaw)),
	}, dirtyRaw)
	if !errors.Is(err, ErrBaselineIncomplete) {
		t.Fatalf("expected ErrBaselineIncomplete before baseline, got %v", err)
	}
	if fb.Status().BaselineComplete {
		t.Fatalf("BaselineComplete must stay false before full baseline")
	}

	// Full baseline compressed with LZ4 (blue 0x001F).
	fullRaw := bytes.Repeat([]byte{0x1F, 0x00}, 8*8)
	fullLZ4 := CompressLZ4Block(fullRaw)
	if err := fb.ApplyPNIBFrame(PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagLZ4 | PNIBFlagRGB565,
		ConnectionEpoch: 1,
		FrameSeq:        1,
		X:               0,
		Y:               0,
		W:               8,
		H:               8,
		DisplayW:        8,
		DisplayH:        8,
		PayloadLen:      uint32(len(fullLZ4)),
	}, fullLZ4); err != nil {
		t.Fatalf("full baseline ApplyPNIBFrame failed: %v", err)
	}

	st := fb.Status()
	if !st.BaselineComplete || st.Protocol != string(ProtocolIDDBulk) || st.FrameSeq != 1 || st.ConnectionEpoch != 1 {
		t.Fatalf("unexpected status after PNIB baseline: %+v", st)
	}
	assertPixel(t, fb, 0, 0, color.RGBA{0, 0, 255, 255})

	// Dirty rect after baseline succeeds.
	if err := fb.ApplyPNIBFrame(PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagRGB565,
		ConnectionEpoch: 1,
		FrameSeq:        2,
		X:               3,
		Y:               4,
		W:               2,
		H:               2,
		DisplayW:        8,
		DisplayH:        8,
		PayloadLen:      uint32(len(dirtyRaw)),
	}, dirtyRaw); err != nil {
		t.Fatalf("dirty rect ApplyPNIBFrame failed: %v", err)
	}
	assertPixel(t, fb, 3, 4, color.RGBA{255, 0, 0, 255})
	assertPixel(t, fb, 0, 0, color.RGBA{0, 0, 255, 255})
	if fb.Status().FrameSeq != 2 {
		t.Fatalf("frame_seq = %d, want 2", fb.Status().FrameSeq)
	}

	// Resync bumps epoch and invalidates baseline; old epoch frame is rejected.
	newEpoch := fb.ResyncWithEpoch(0)
	if newEpoch != 2 {
		t.Fatalf("newEpoch = %d, want 2", newEpoch)
	}
	if fb.Status().BaselineComplete {
		t.Fatalf("BaselineComplete must be false after resync")
	}
	if _, err := fb.FrameJPEG(); !errors.Is(err, ErrBaselineIncomplete) {
		t.Fatalf("expected ErrBaselineIncomplete after resync, got %v", err)
	}
	err = fb.ApplyPNIBFrame(PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagLZ4 | PNIBFlagRGB565,
		ConnectionEpoch: 1,
		FrameSeq:        3,
		X:               0,
		Y:               0,
		W:               8,
		H:               8,
		DisplayW:        8,
		DisplayH:        8,
		PayloadLen:      uint32(len(fullLZ4)),
	}, fullLZ4)
	if !errors.Is(err, ErrPNIBStaleEpoch) {
		t.Fatalf("expected ErrPNIBStaleEpoch for epoch 1 < 2, got %v", err)
	}
}

func TestPNIBApplyJPEGFullAndDirtyRect(t *testing.T) {
	fb := NewFramebuffer(16, 16, 85, "ffs")
	fb.SetEncodeInterval(0)
	fb.SetConnected(true)

	if err := fb.SetPNIBMode(16, 16, PNIBFlagJPEG, 0); err != nil {
		t.Fatalf("SetPNIBMode failed: %v", err)
	}
	epoch := fb.Status().ConnectionEpoch
	if epoch != 2 {
		t.Fatalf("expected epoch 2 after connect + SetPNIBMode, got %d", epoch)
	}

	encodeSolidJPEG := func(w, h int, c color.RGBA) []byte {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.SetRGBA(x, y, c)
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
			t.Fatalf("jpeg.Encode failed: %v", err)
		}
		return buf.Bytes()
	}

	baseJPEG := encodeSolidJPEG(16, 16, color.RGBA{10, 20, 220, 255})
	if err := fb.ApplyPNIBFrame(PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagJPEG,
		ConnectionEpoch: uint32(epoch),
		FrameSeq:        1,
		X:               0,
		Y:               0,
		W:               16,
		H:               16,
		DisplayW:        16,
		DisplayH:        16,
		PayloadLen:      uint32(len(baseJPEG)),
	}, baseJPEG); err != nil {
		t.Fatalf("full JPEG baseline failed: %v", err)
	}

	snap, err := fb.FrameJPEG()
	if err != nil || !snap.BaselineComplete {
		t.Fatalf("FrameJPEG after JPEG baseline failed: err=%v, snap=%+v", err, snap)
	}

	// Dirty JPEG with mismatched dimensions must fail.
	badJPEG := encodeSolidJPEG(4, 4, color.RGBA{220, 10, 10, 255})
	if err := fb.ApplyPNIBFrame(PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagJPEG,
		ConnectionEpoch: uint32(epoch),
		FrameSeq:        2,
		X:               4,
		Y:               4,
		W:               8,
		H:               8,
		DisplayW:        16,
		DisplayH:        16,
		PayloadLen:      uint32(len(badJPEG)),
	}, badJPEG); err == nil {
		t.Fatalf("expected error for JPEG bounds mismatch")
	}

	// Matching dirty JPEG succeeds.
	dirtyJPEG := encodeSolidJPEG(8, 8, color.RGBA{230, 20, 20, 255})
	if err := fb.ApplyPNIBFrame(PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagJPEG,
		ConnectionEpoch: uint32(epoch),
		FrameSeq:        3,
		X:               4,
		Y:               4,
		W:               8,
		H:               8,
		DisplayW:        16,
		DisplayH:        16,
		PayloadLen:      uint32(len(dirtyJPEG)),
	}, dirtyJPEG); err != nil {
		t.Fatalf("dirty JPEG failed: %v", err)
	}

	pxIn, _ := fb.PixelAt(8, 8)
	pxOut, _ := fb.PixelAt(1, 1)
	if pxIn.R < 180 || pxIn.B > 60 {
		t.Fatalf("expected reddish dirty rect pixel at (8,8), got %+v", pxIn)
	}
	if pxOut.B < 180 || pxOut.R > 60 {
		t.Fatalf("expected bluish background pixel at (1,1), got %+v", pxOut)
	}
}

func TestRunPNIBBulkStream(t *testing.T) {
	fb := NewFramebuffer(16, 16, 75, "ffs")
	fb.SetEncodeInterval(0)
	fb.SetConnected(true)

	fullRaw := bytes.Repeat([]byte{0xE0, 0x07}, 16*16) // Green
	fullLZ4 := CompressLZ4Block(fullRaw)
	h1 := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagLZ4 | PNIBFlagRGB565,
		ConnectionEpoch: 1,
		FrameSeq:        1,
		X:               0,
		Y:               0,
		W:               16,
		H:               16,
		DisplayW:        16,
		DisplayH:        16,
		PayloadLen:      uint32(len(fullLZ4)),
	}

	dirtyRaw := bytes.Repeat([]byte{0xFF, 0xFF}, 4*4) // White
	h2 := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagRGB565,
		ConnectionEpoch: 1,
		FrameSeq:        2,
		X:               2,
		Y:               2,
		W:               4,
		H:               4,
		DisplayW:        16,
		DisplayH:        16,
		PayloadLen:      uint32(len(dirtyRaw)),
	}

	var stream bytes.Buffer
	stream.Write(h1.Encode())
	stream.Write(fullLZ4)
	stream.Write(h2.Encode())
	stream.Write(dirtyRaw)

	err := RunPNIBBulkStream(context.Background(), &stream, fb)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("RunPNIBBulkStream ended with %v, want io.EOF", err)
	}
	st := fb.Status()
	if !st.BaselineComplete || st.FrameSeq != 2 || st.Frames != 2 {
		t.Fatalf("unexpected status after stream: %+v", st)
	}
	assertPixel(t, fb, 0, 0, color.RGBA{0, 255, 0, 255})
	assertPixel(t, fb, 3, 3, color.RGBA{255, 255, 255, 255})
}

func TestPNIBDisplayConfigAndStatusWireAndSeqWrap(t *testing.T) {
	if PNIBReqGetConfig != 0x74 || PNIBDisplayConfigSize != 16 {
		t.Fatalf("unexpected PNIB config constants: req=0x%02x size=%d", PNIBReqGetConfig, PNIBDisplayConfigSize)
	}

	st := PNIBStatus{
		ConnectionEpoch:  9,
		LastFrameSeq:     12,
		Width:            1280,
		Height:           720,
		BaselineComplete: 1,
		StatusCode:       PNIBStatusOK,
		DesiredTopology:  PNIBTopologyExtend,
		ConfigSeq:        254,
	}
	rawSt := st.Encode()
	if len(rawSt) != PNIBStatusSize || rawSt[14] != PNIBTopologyExtend || rawSt[15] != 254 {
		t.Fatalf("unexpected PNIBStatus wire bytes [14..15]: %x", rawSt)
	}
	decSt, err := DecodePNIBStatus(rawSt)
	if err != nil || decSt != st {
		t.Fatalf("PNIBStatus decode mismatch: %+v, err=%v", decSt, err)
	}

	cfg := PNIBDisplayConfig{
		DesiredWidth:     1920,
		DesiredHeight:    1080,
		DesiredRefreshHz: 60,
		StreamMaxWidth:   1280,
		StreamMaxHeight:  720,
		DesiredTopology:  PNIBTopologyClone,
		ConfigSeq:        42,
		MaxRefreshHz:     60,
		Reserved:         0,
	}
	rawCfg := cfg.Encode()
	if len(rawCfg) != 16 || rawCfg[10] != PNIBTopologyClone || rawCfg[11] != 42 {
		t.Fatalf("unexpected PNIBDisplayConfig wire bytes: %x", rawCfg)
	}
	if binary.LittleEndian.Uint16(rawCfg[0:2]) != 1920 ||
		binary.LittleEndian.Uint16(rawCfg[2:4]) != 1080 ||
		binary.LittleEndian.Uint16(rawCfg[4:6]) != 60 ||
		binary.LittleEndian.Uint16(rawCfg[6:8]) != 1280 ||
		binary.LittleEndian.Uint16(rawCfg[8:10]) != 720 ||
		binary.LittleEndian.Uint16(rawCfg[12:14]) != 60 {
		t.Fatalf("unexpected LE field encoding in PNIBDisplayConfig: %x", rawCfg)
	}
	decCfg, err := DecodePNIBDisplayConfig(rawCfg)
	if err != nil || decCfg != cfg {
		t.Fatalf("PNIBDisplayConfig decode mismatch: %+v, err=%v", decCfg, err)
	}

	// Default config on Framebuffer and 255 -> 1 ConfigSeq wrap.
	fb := NewFramebuffer(1280, 720, 75, "ffs")
	defCfg := fb.DisplayConfig()
	if defCfg.DesiredWidth != 1920 || defCfg.DesiredHeight != 1080 || defCfg.DesiredRefreshHz != 60 ||
		defCfg.StreamMaxWidth != 1280 || defCfg.StreamMaxHeight != 720 ||
		defCfg.DesiredTopology != PNIBTopologyClone || defCfg.ConfigSeq != 1 || defCfg.MaxRefreshHz != 60 {
		t.Fatalf("unexpected default DisplayConfig: %+v", defCfg)
	}

	badW := 320
	if _, err := fb.SetDisplayConfig(DisplayConfigUpdate{DesiredWidth: &badW}); err == nil {
		t.Fatalf("expected error for out-of-range DesiredWidth=320")
	}
	badTopo := uint8(9)
	if _, err := fb.SetDisplayConfig(DisplayConfigUpdate{DesiredTopology: &badTopo}); err == nil {
		t.Fatalf("expected error for invalid DesiredTopology=9")
	}

	ext := PNIBTopologyExtend
	for i := 0; i < 254; i++ {
		updated, err := fb.SetDisplayConfig(DisplayConfigUpdate{DesiredTopology: &ext})
		if err != nil {
			t.Fatalf("SetDisplayConfig step %d failed: %v", i, err)
		}
		if i == 253 && updated.ConfigSeq != 255 {
			t.Fatalf("expected ConfigSeq=255 at step 253, got %d", updated.ConfigSeq)
		}
	}
	wrapped, err := fb.SetDisplayConfig(DisplayConfigUpdate{DesiredTopology: &ext})
	if err != nil || wrapped.ConfigSeq != 1 {
		t.Fatalf("expected ConfigSeq wrap 255 -> 1, got %+v err=%v", wrapped, err)
	}
}

func TestRGB565LUTMatchesBitExpansion(t *testing.T) {
	samples := []uint16{0x0000, 0xFFFF, 0xF800, 0x07E0, 0x001F, 0x1234, 0xABCD, 0x8410}
	for _, v := range samples {
		r5 := uint8((v >> 11) & 0x1F)
		g6 := uint8((v >> 5) & 0x3F)
		b5 := uint8(v & 0x1F)
		want := [4]byte{
			(r5 << 3) | (r5 >> 2),
			(g6 << 2) | (g6 >> 4),
			(b5 << 3) | (b5 >> 2),
			255,
		}
		if got := rgb565ToRGBALUT[v]; got != want {
			t.Fatalf("rgb565 LUT mismatch for 0x%04x: got=%v want=%v", v, got, want)
		}
	}
}

func TestPNIBFullJPEGZeroDecodePassthroughAndValidation(t *testing.T) {
	fb := NewFramebuffer(16, 16, 75, "ffs")
	fb.SetEncodeInterval(0)
	fb.SetConnected(true)
	if err := fb.SetPNIBMode(16, 16, PNIBFlagJPEG, 0); err != nil {
		t.Fatalf("SetPNIBMode failed: %v", err)
	}
	epoch := uint32(fb.Status().ConnectionEpoch)

	encodeRect := func(w, h int, c color.RGBA) []byte {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.SetRGBA(x, y, c)
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
			t.Fatalf("jpeg.Encode failed: %v", err)
		}
		return buf.Bytes()
	}

	// Reject truncated/non-JPEG payload before accepting baseline.
	badMagic := []byte{0x00, 0x01, 0x02, 0x03, 0x04}
	if err := fb.ApplyPNIBFrame(PNIBFrameHeader{
		Magic: PNIBMagic, Version: PNIBVersion, Flags: PNIBFlagFullBaseline | PNIBFlagJPEG,
		ConnectionEpoch: epoch, FrameSeq: 1, W: 16, H: 16, DisplayW: 16, DisplayH: 16,
		PayloadLen: uint32(len(badMagic)),
	}, badMagic); err == nil {
		t.Fatalf("expected invalid JPEG error")
	}

	// Reject dimension mismatch even in zero-decode header validator.
	wrongSize := encodeRect(8, 8, color.RGBA{10, 20, 30, 255})
	if err := fb.ApplyPNIBFrame(PNIBFrameHeader{
		Magic: PNIBMagic, Version: PNIBVersion, Flags: PNIBFlagFullBaseline | PNIBFlagJPEG,
		ConnectionEpoch: epoch, FrameSeq: 2, W: 16, H: 16, DisplayW: 16, DisplayH: 16,
		PayloadLen: uint32(len(wrongSize)),
	}, wrongSize); err == nil {
		t.Fatalf("expected JPEG dimension mismatch error")
	}

	// Valid full-frame JPEG must be passed through verbatim (byte-for-byte).
	baseJPEG := encodeRect(16, 16, color.RGBA{25, 130, 210, 255})
	if err := fb.ApplyPNIBFrame(PNIBFrameHeader{
		Magic: PNIBMagic, Version: PNIBVersion, Flags: PNIBFlagFullBaseline | PNIBFlagJPEG,
		ConnectionEpoch: epoch, FrameSeq: 3, W: 16, H: 16, DisplayW: 16, DisplayH: 16,
		PayloadLen: uint32(len(baseJPEG)),
	}, baseJPEG); err != nil {
		t.Fatalf("ApplyPNIBFrame full JPEG failed: %v", err)
	}
	snap, err := fb.FrameJPEG()
	if err != nil || !snap.BaselineComplete {
		t.Fatalf("FrameJPEG failed: err=%v snap=%+v", err, snap)
	}
	if !bytes.Equal(snap.JPEG, baseJPEG) {
		t.Fatalf("expected exact byte-for-byte JPEG passthrough (%d vs %d bytes)", len(snap.JPEG), len(baseJPEG))
	}

	// Dirty JPEG after zero-decode baseline lazily materializes RGBA backing buffer.
	dirtyJPEG := encodeRect(4, 4, color.RGBA{240, 20, 20, 255})
	if err := fb.ApplyPNIBFrame(PNIBFrameHeader{
		Magic: PNIBMagic, Version: PNIBVersion, Flags: PNIBFlagJPEG,
		ConnectionEpoch: epoch, FrameSeq: 4, X: 2, Y: 2, W: 4, H: 4, DisplayW: 16, DisplayH: 16,
		PayloadLen: uint32(len(dirtyJPEG)),
	}, dirtyJPEG); err != nil {
		t.Fatalf("dirty JPEG after zero-decode baseline failed: %v", err)
	}
	assertNear := func(x, y int, want color.RGBA) {
		t.Helper()
		fb.mu.Lock()
		got := fb.rgba.RGBAAt(x, y)
		fb.mu.Unlock()
		diff := func(a, b uint8) int {
			if a > b {
				return int(a - b)
			}
			return int(b - a)
		}
		if diff(got.R, want.R) > 6 || diff(got.G, want.G) > 6 || diff(got.B, want.B) > 6 {
			t.Fatalf("pixel(%d,%d) = %+v, want ~%+v", x, y, got, want)
		}
	}
	assertNear(3, 3, color.RGBA{240, 20, 20, 255})
	assertNear(0, 0, color.RGBA{25, 130, 210, 255})
}
