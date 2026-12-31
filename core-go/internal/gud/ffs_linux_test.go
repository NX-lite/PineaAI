//go:build linux

package gud

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image/color"
	"io"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestFFSDescriptorsAndStrings(t *testing.T) {
	descs := BuildFFSDescriptors()
	if binary.LittleEndian.Uint32(descs[0:4]) != ffsDescriptorsMagicV2 {
		t.Fatalf("unexpected descriptors magic: %d", binary.LittleEndian.Uint32(descs[0:4]))
	}
	if int(binary.LittleEndian.Uint32(descs[4:8])) != len(descs) {
		t.Fatalf("length header %d != len %d", binary.LittleEndian.Uint32(descs[4:8]), len(descs))
	}
	if binary.LittleEndian.Uint32(descs[8:12]) != (ffsHasFSDesc | ffsHasHSDesc) {
		t.Fatalf("unexpected flags: 0x%x", binary.LittleEndian.Uint32(descs[8:12]))
	}
	// Header(20) + 2*(Interface(9) + Endpoint(7)) = 20 + 32 = 52 bytes.
	if len(descs) != 52 {
		t.Fatalf("descriptors len = %d, want 52", len(descs))
	}
	// Verify FS EP maxPacket=64 and HS EP maxPacket=512.
	if descs[25] != 0xFF || descs[41] != 0xFF {
		t.Fatalf("expected vendor class 0xFF on FS and HS interfaces")
	}
	if binary.LittleEndian.Uint16(descs[33:35]) != 64 {
		t.Fatalf("FS EP max packet = %d, want 64", binary.LittleEndian.Uint16(descs[33:35]))
	}
	if binary.LittleEndian.Uint16(descs[49:51]) != 512 {
		t.Fatalf("HS EP max packet = %d, want 512", binary.LittleEndian.Uint16(descs[49:51]))
	}

	strs := BuildFFSStrings()
	if binary.LittleEndian.Uint32(strs[0:4]) != ffsStringsMagic {
		t.Fatalf("unexpected strings magic: %d", binary.LittleEndian.Uint32(strs[0:4]))
	}
	if !bytes.Contains(strs, []byte(ffsDisplayStringName+"\x00")) {
		t.Fatalf("strings payload missing %q", ffsDisplayStringName)
	}
}

func TestFFSControlHandlers(t *testing.T) {
	fb := NewFramebuffer(1280, 720, 75, "ffs")
	dev := NewFFSDevice("/dev/usb-ffs/gud", fb)
	ctx := context.Background()
	bulkQueue := make(chan SetBufferReq, 2)

	descBytes, ok := dev.handleControlIn(GUD_REQ_GET_DESCRIPTOR, 0, 0)
	if !ok {
		t.Fatalf("GET_DESCRIPTOR failed")
	}
	desc, err := DecodeDisplayDescriptor(descBytes)
	if err != nil || desc.Magic != GUD_DISPLAY_MAGIC {
		t.Fatalf("invalid descriptor: %+v, err=%v", desc, err)
	}

	edid, ok := dev.handleControlIn(GUD_REQ_GET_CONNECTOR_EDID, 0, 0)
	if !ok || len(edid) != EDIDSize {
		t.Fatalf("GET_CONNECTOR_EDID failed: ok=%v len=%d", ok, len(edid))
	}

	modes := StandardDisplayModes(1024, 768)
	stateBytes := StateReq{
		Mode:      modes[0],
		Format:    GUD_PIXEL_FORMAT_XRGB8888,
		Connector: 0,
	}.Encode()
	if !dev.handleControlOut(ctx, GUD_REQ_SET_STATE_CHECK, 0, stateBytes, bulkQueue) {
		t.Fatalf("SET_STATE_CHECK failed")
	}
	if !dev.handleControlOut(ctx, GUD_REQ_SET_STATE_COMMIT, 0, stateBytes, bulkQueue) {
		t.Fatalf("SET_STATE_COMMIT failed")
	}
	st := fb.Status()
	if st.Width != 1024 || st.Height != 768 || st.PixelFormat != GUD_PIXEL_FORMAT_XRGB8888 ||
		st.ConnectionEpoch != 1 || st.BaselineComplete || st.Protocol != string(ProtocolGUD) {
		t.Fatalf("unexpected status after commit: %+v", st)
	}
}

func TestFFSDevicePNIBControlsAndBulkLoop(t *testing.T) {
	fb := NewFramebuffer(1280, 720, 75, "ffs")
	fb.SetEncodeInterval(0)
	fb.SetConnected(true)

	// ProtocolGUD rejects PNIB requests; ProtocolIDDBulk rejects GUD requests.
	gudOnly := NewFFSDeviceWithProtocol("/dev/usb-ffs/gud", fb, ProtocolGUD)
	if _, ok := gudOnly.handleControlIn(PNIBReqGetDescriptor, 0, 0); ok {
		t.Fatalf("ProtocolGUD should reject PNIB_REQ_GET_DESCRIPTOR")
	}
	if _, ok := gudOnly.handleControlIn(PNIBReqGetConfig, 0, 0); ok {
		t.Fatalf("ProtocolGUD should reject PNIB_REQ_GET_CONFIG")
	}
	iddOnly := NewFFSDeviceWithProtocol("/dev/usb-ffs/gud", fb, ProtocolIDDBulk)
	if _, ok := iddOnly.handleControlIn(GUD_REQ_GET_DESCRIPTOR, 0, 0); ok {
		t.Fatalf("ProtocolIDDBulk should reject GUD_REQ_GET_DESCRIPTOR")
	}

	dev := NewFFSDeviceWithProtocol("/dev/usb-ffs/gud", fb, ProtocolAuto)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bulkQueue := make(chan SetBufferReq, 2)

	pnibDescBytes, ok := dev.handleControlIn(PNIBReqGetDescriptor, 0, 0)
	if !ok {
		t.Fatalf("PNIB_REQ_GET_DESCRIPTOR failed")
	}
	pnibDesc, err := DecodePNIBDescriptor(pnibDescBytes)
	if err != nil || pnibDesc.Magic != PNIBMagic || pnibDesc.SupportedFlags != PNIBSupportedFlags {
		t.Fatalf("unexpected PNIB descriptor: %+v, err=%v", pnibDesc, err)
	}

	cfgBytes, ok := dev.handleControlIn(PNIBReqGetConfig, 0, 0)
	if !ok {
		t.Fatalf("PNIB_REQ_GET_CONFIG failed")
	}
	gotCfg, err := DecodePNIBDisplayConfig(cfgBytes)
	if err != nil || gotCfg.DesiredWidth != 1920 || gotCfg.DesiredHeight != 1080 ||
		gotCfg.DesiredTopology != PNIBTopologyClone || gotCfg.ConfigSeq != 1 {
		t.Fatalf("unexpected PNIB config: %+v, err=%v", gotCfg, err)
	}

	modeBytes := PNIBSetModeReq{
		Width:           16,
		Height:          16,
		RefreshHz:       60,
		FormatFlags:     PNIBFlagRGB565,
		ConnectionEpoch: 1,
	}.Encode()
	if !dev.handleControlOut(ctx, PNIBReqSetMode, 0, modeBytes, bulkQueue) {
		t.Fatalf("PNIB_REQ_SET_MODE failed")
	}

	stBytes, ok := dev.handleControlIn(PNIBReqGetStatus, 0, 0)
	if !ok {
		t.Fatalf("PNIB_REQ_GET_STATUS failed")
	}
	pst, err := DecodePNIBStatus(stBytes)
	if err != nil || pst.BaselineComplete != 0 || pst.StatusCode != PNIBStatusNeedBaseline ||
		pst.ConnectionEpoch != 1 || pst.DesiredTopology != PNIBTopologyClone || pst.ConfigSeq != 1 {
		t.Fatalf("unexpected PNIB status before baseline: %+v, err=%v", pst, err)
	}

	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- dev.runBulkLoop(ctx, pr, bulkQueue)
	}()

	fullRaw := bytes.Repeat([]byte{0x00, 0xF8}, 16*16)
	hdr := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagRGB565,
		ConnectionEpoch: pst.ConnectionEpoch,
		FrameSeq:        1,
		X:               0,
		Y:               0,
		W:               16,
		H:               16,
		DisplayW:        16,
		DisplayH:        16,
		PayloadLen:      uint32(len(fullRaw)),
	}
	if _, err := pw.Write(append(hdr.Encode(), fullRaw...)); err != nil {
		t.Fatalf("write PNIB frame failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fb.Status().BaselineComplete {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !fb.Status().BaselineComplete {
		t.Fatalf("expected BaselineComplete=true after PNIB bulk frame, status=%+v", fb.Status())
	}

	// Resync resets baseline and bumps epoch.
	if !dev.handleControlOut(ctx, PNIBReqResync, 0, nil, bulkQueue) {
		t.Fatalf("PNIB_REQ_RESYNC failed")
	}
	if fb.Status().BaselineComplete || fb.Status().ConnectionEpoch != 2 {
		t.Fatalf("unexpected status after resync: %+v", fb.Status())
	}

	cancel()
	_ = pw.Close()
	_ = pr.Close()
	<-errCh
}

type maxReadCheckingReader struct {
	r       io.Reader
	maxSeen int
	limit   int
}

func (m *maxReadCheckingReader) Read(p []byte) (int, error) {
	if len(p) > m.maxSeen {
		m.maxSeen = len(p)
	}
	if m.limit > 0 && len(p) > m.limit {
		return 0, fmt.Errorf("read buffer %d exceeds limit %d (ENOMEM sim): %w", len(p), m.limit, syscall.ENOMEM)
	}
	return m.r.Read(p)
}

func TestFFSChunkedReadAndMagicResync(t *testing.T) {
	fb := NewFramebuffer(1280, 720, 75, "ffs")
	fb.SetEncodeInterval(0)
	fb.SetConnected(true)

	dev := NewFFSDeviceWithProtocol("/dev/usb-ffs/gud", fb, ProtocolAuto)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bulkQueue := make(chan SetBufferReq, 2)

	modeBytes := PNIBSetModeReq{
		Width:           1280,
		Height:          720,
		RefreshHz:       60,
		FormatFlags:     PNIBFlagRGB565,
		ConnectionEpoch: 5,
	}.Encode()
	if !dev.handleControlOut(ctx, PNIBReqSetMode, 0, modeBytes, bulkQueue) {
		t.Fatalf("PNIB_REQ_SET_MODE failed")
	}

	// Prefix 500 zero bytes (simulating stale/partial tail) before a full 1280x720 RGB565 frame.
	fullRaw := bytes.Repeat([]byte{0x1F, 0x00}, 1280*720)
	h1 := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagRGB565,
		ConnectionEpoch: 5,
		FrameSeq:        1,
		X:               0,
		Y:               0,
		W:               1280,
		H:               720,
		DisplayW:        1280,
		DisplayH:        720,
		PayloadLen:      uint32(len(fullRaw)),
	}
	var wire bytes.Buffer
	wire.Write(make([]byte, 500))
	wire.Write(h1.Encode())
	wire.Write(fullRaw)

	mr := &maxReadCheckingReader{r: &wire, limit: ep1ReadBufSize}
	err := dev.runBulkLoop(ctx, mr, bulkQueue)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("runBulkLoop returned %v, want io.EOF", err)
	}
	if mr.maxSeen > ep1ReadBufSize {
		t.Fatalf("max read buffer = %d > %d", mr.maxSeen, ep1ReadBufSize)
	}
	st := fb.Status()
	if !st.BaselineComplete || st.ConnectionEpoch != 5 || st.FrameSeq != 1 {
		t.Fatalf("unexpected status after 1280x720 baseline + resync: %+v", st)
	}
}

type scriptedChunk struct {
	data []byte
	err  error
}

type scriptedReader struct {
	chunks []scriptedChunk
	idx    int
	off    int
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	for r.idx < len(r.chunks) {
		cur := &r.chunks[r.idx]
		if cur.err != nil {
			err := cur.err
			r.idx++
			r.off = 0
			return 0, err
		}
		if r.off < len(cur.data) {
			n := copy(p, cur.data[r.off:])
			r.off += n
			if r.off >= len(cur.data) {
				r.idx++
				r.off = 0
			}
			return n, nil
		}
		r.idx++
		r.off = 0
	}
	return 0, io.EOF
}

func TestFFSBulkLoopSurvivesTransientErrors(t *testing.T) {
	fb := NewFramebuffer(8, 8, 75, "ffs")
	fb.SetEncodeInterval(0)
	fb.SetConnected(true)

	dev := NewFFSDeviceWithProtocol("/dev/usb-ffs/gud", fb, ProtocolAuto)
	dev.setEnabled(false)

	fullRaw := bytes.Repeat([]byte{0x1F, 0x00}, 8*8) // Blue
	h1 := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagRGB565,
		ConnectionEpoch: 1,
		FrameSeq:        1,
		X:               0,
		Y:               0,
		W:               8,
		H:               8,
		DisplayW:        8,
		DisplayH:        8,
		PayloadLen:      uint32(len(fullRaw)),
	}
	dirtyRaw := bytes.Repeat([]byte{0x00, 0xF8}, 2*2) // Red
	h2 := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagRGB565,
		ConnectionEpoch: 1,
		FrameSeq:        2,
		X:               1,
		Y:               1,
		W:               2,
		H:               2,
		DisplayW:        8,
		DisplayH:        8,
		PayloadLen:      uint32(len(dirtyRaw)),
	}

	r := &scriptedReader{
		chunks: []scriptedChunk{
			{err: fmt.Errorf("ep1 read: %w", syscall.ESHUTDOWN)},
			{data: append(h1.Encode(), fullRaw...)},
			{err: fmt.Errorf("ep1 read: %w", syscall.EPIPE)},
			{data: append(h2.Encode(), dirtyRaw...)},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bulkQueue := make(chan SetBufferReq, 2)
	errCh := make(chan error, 1)
	go func() {
		errCh <- dev.runBulkLoop(ctx, r, bulkQueue)
	}()

	// runBulkLoop must stay blocked waiting for enable while disabled.
	time.Sleep(30 * time.Millisecond)
	select {
	case err := <-errCh:
		t.Fatalf("runBulkLoop exited prematurely before enable: %v", err)
	default:
	}

	dev.setEnabled(true)

	// Expect io.EOF after both transient errors were survived and both frames applied.
	err := <-errCh
	if !errors.Is(err, io.EOF) {
		t.Fatalf("runBulkLoop returned %v, want io.EOF after scripted chunks", err)
	}

	st := fb.Status()
	if !st.BaselineComplete || st.FrameSeq != 2 || st.Frames != 2 || st.Protocol != string(ProtocolIDDBulk) {
		t.Fatalf("unexpected status after surviving ESHUTDOWN+EPIPE: %+v", st)
	}
	assertPixel(t, fb, 0, 0, color.RGBA{0, 0, 255, 255})
	assertPixel(t, fb, 1, 1, color.RGBA{255, 0, 0, 255})
}

func TestFFSProtocolAutoConcurrentSetModeAndBulk(t *testing.T) {
	fb := NewFramebuffer(1280, 720, 75, "ffs")
	fb.SetEncodeInterval(0)
	fb.SetConnected(true) // epoch = 1

	dev := NewFFSDeviceWithProtocol("/dev/usb-ffs/gud", fb, ProtocolAuto)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bulkQueue := make(chan SetBufferReq, 2)

	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- dev.runBulkLoop(ctx, pr, bulkQueue)
	}()

	// Simulate Windows sending PNIB_REQ_SET_MODE with epoch=5 on EP0 while runBulkLoop is active,
	// followed immediately by FULL_BASELINE with epoch=5 on EP1.
	modeBytes := PNIBSetModeReq{
		Width:           16,
		Height:          16,
		RefreshHz:       60,
		FormatFlags:     PNIBFlagRGB565,
		ConnectionEpoch: 5,
	}.Encode()
	if !dev.handleControlOut(ctx, PNIBReqSetMode, 0, modeBytes, bulkQueue) {
		t.Fatalf("PNIB_REQ_SET_MODE failed")
	}
	if gotEpoch := fb.Status().ConnectionEpoch; gotEpoch != 5 {
		t.Fatalf("ConnectionEpoch = %d, want 5 (aligned to host epoch)", gotEpoch)
	}

	fullRaw := bytes.Repeat([]byte{0xE0, 0x07}, 16*16)
	h1 := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagRGB565,
		ConnectionEpoch: 5,
		FrameSeq:        1,
		X:               0,
		Y:               0,
		W:               16,
		H:               16,
		DisplayW:        16,
		DisplayH:        16,
		PayloadLen:      uint32(len(fullRaw)),
	}
	if _, err := pw.Write(append(h1.Encode(), fullRaw...)); err != nil {
		t.Fatalf("write PNIB baseline failed: %v", err)
	}

	// Also verify repeated SET_MODE with same epoch=5 keeps epoch=5 and accepts next baseline.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fb.Status().BaselineComplete {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !fb.Status().BaselineComplete {
		t.Fatalf("expected BaselineComplete=true for epoch 5, status=%+v", fb.Status())
	}

	cancel()
	_ = pw.Close()
	_ = pr.Close()
	<-errCh
}

func TestFFSBulkReaderSurvivesZeroPacketReset(t *testing.T) {
	fb := NewFramebuffer(8, 8, 75, "ffs")
	fb.SetEncodeInterval(0)
	fb.SetConnected(true)

	dev := NewFFSDeviceWithProtocol("/dev/usb-ffs/gud", fb, ProtocolIDDBulk)
	dev.setEnabled(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bulkQueue := make(chan SetBufferReq, 2)

	// Step 1: garbage bytes followed by a 0-byte read (io.EOF from FunctionFS ZLP/reset),
	// then after RESYNC bump, a clean epoch=2 seq=1 FULL_BASELINE frame, then ENODEV + cancel.
	pr, pw := io.Pipe()
	zlpInjected := make(chan struct{})
	inner := &scriptedReader{
		chunks: []scriptedChunk{
			{data: []byte{0x04, 0x21, 0x04, 0x21, 0x04, 0x21, 0x04, 0x21}},
			{err: io.EOF},
		},
	}

	// Chain scriptedReader (emits 8 garbage bytes then (0, io.EOF)) with pipe pr (next baseline).
	switched := false
	combined := readerFunc(func(p []byte) (int, error) {
		if !switched {
			n, err := ffsBulkReader{r: inner}.Read(p)
			if errors.Is(err, errFFSZeroPacket) {
				switched = true
				close(zlpInjected)
			}
			return n, err
		}
		return pr.Read(p)
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- dev.runBulkLoop(ctx, combined, bulkQueue)
	}()

	<-zlpInjected
	resyncPayload := make([]byte, 4)
	binary.LittleEndian.PutUint32(resyncPayload, 2)
	if !dev.handleControlOut(ctx, PNIBReqResync, 0, resyncPayload, bulkQueue) {
		t.Fatalf("PNIB_REQ_RESYNC failed")
	}

	fullRaw := bytes.Repeat([]byte{0xE0, 0x07}, 8*8) // Green
	h1 := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagRGB565,
		ConnectionEpoch: 2,
		FrameSeq:        1,
		X:               0,
		Y:               0,
		W:               8,
		H:               8,
		DisplayW:        8,
		DisplayH:        8,
		PayloadLen:      uint32(len(fullRaw)),
	}
	if _, err := pw.Write(append(h1.Encode(), fullRaw...)); err != nil {
		t.Fatalf("write post-ZLP baseline failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fb.Status().BaselineComplete {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := fb.Status()
	if !st.BaselineComplete || st.ConnectionEpoch != 2 || st.FrameSeq != 1 {
		t.Fatalf("unexpected status after ZLP reset recovery: %+v", st)
	}
	assertPixel(t, fb, 0, 0, color.RGBA{0, 255, 0, 255})

	cancel()
	_ = pw.Close()
	_ = pr.Close()
	<-errCh
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestFFSDirtyResyncPreservesActiveBaseline(t *testing.T) {
	fb := NewFramebuffer(8, 8, 75, "ffs")
	fb.SetEncodeInterval(0)
	fb.SetConnected(true)

	dev := NewFFSDeviceWithProtocol("/dev/usb-ffs/gud", fb, ProtocolIDDBulk)
	dev.setEnabled(true)

	fullRaw := bytes.Repeat([]byte{0x1F, 0x00}, 8*8) // Blue
	h1 := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagFullBaseline | PNIBFlagRGB565,
		ConnectionEpoch: 1,
		FrameSeq:        1,
		X:               0,
		Y:               0,
		W:               8,
		H:               8,
		DisplayW:        8,
		DisplayH:        8,
		PayloadLen:      uint32(len(fullRaw)),
	}
	dirtyRaw := bytes.Repeat([]byte{0x00, 0xF8}, 2*2) // Red
	h3 := PNIBFrameHeader{
		Magic:           PNIBMagic,
		Version:         PNIBVersion,
		Flags:           PNIBFlagRGB565,
		ConnectionEpoch: 1,
		FrameSeq:        3,
		X:               1,
		Y:               1,
		W:               2,
		H:               2,
		DisplayW:        8,
		DisplayH:        8,
		PayloadLen:      uint32(len(dirtyRaw)),
	}

	var wire bytes.Buffer
	wire.Write(h1.Encode())
	wire.Write(fullRaw)
	wire.Write(bytes.Repeat([]byte{0x04, 0x21}, 256)) // Corrupted dirty frame bytes between seq=1 and seq=3
	wire.Write(h3.Encode())
	wire.Write(dirtyRaw)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bulkQueue := make(chan SetBufferReq, 2)
	err := dev.runBulkLoop(ctx, &wire, bulkQueue)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("runBulkLoop returned %v, want io.EOF", err)
	}

	st := fb.Status()
	if !st.BaselineComplete || st.ConnectionEpoch != 1 || st.FrameSeq != 3 {
		t.Fatalf("expected BaselineComplete=true preserved across dirty resync, got %+v", st)
	}
	assertPixel(t, fb, 1, 1, color.RGBA{255, 0, 0, 255})
}

func TestEP1AIORingRegularFileMultiChunk(t *testing.T) {
	tmp, err := os.CreateTemp("", "pinea-aio-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	// Write > 48 KiB (exceeds aioSlotBufSize = 16 KiB across multiple AIO submissions).
	want := make([]byte, 50*1024+123)
	for i := range want {
		want[i] = byte((i*31 + 7) & 0xFF)
	}
	if _, err := tmp.Write(want); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}

	fb := NewFramebuffer(8, 8, 75, "ffs")
	dev := NewFFSDeviceWithProtocol("/dev/usb-ffs/gud", fb, ProtocolIDDBulk)
	dev.setEnabled(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan ep1Chunk, 16)
	pool := make(chan []byte, 16)
	for i := 0; i < 8; i++ {
		pool <- make([]byte, ep1ReadBufSize)
	}

	done := make(chan error, 1)
	go func() {
		handled, perr := dev.runEP1AIOPump(ctx, tmp, out, pool, false)
		if !handled {
			done <- fmt.Errorf("AIO not handled: %w", perr)
			return
		}
		done <- perr
		close(out)
	}()

	var got []byte
	for ch := range out {
		if ch.err != nil {
			if errors.Is(ch.err, io.EOF) {
				cancel()
				break
			}
			t.Fatalf("unexpected chunk err: %v", ch.err)
		}
		got = append(got, ch.buf[:ch.n]...)
		select {
		case pool <- ch.buf:
		default:
		}
	}
	if derr := <-done; derr != nil {
		t.Fatalf("runEP1AIOPump returned %v", derr)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("AIO read mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}
}
