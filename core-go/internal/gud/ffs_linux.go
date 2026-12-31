//go:build linux

package gud

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const (
	ffsDescriptorsMagicV2 uint32 = 3
	ffsStringsMagic       uint32 = 2
	ffsHasFSDesc          uint32 = 1
	ffsHasHSDesc          uint32 = 2

	ffsEventBind    uint8 = 0
	ffsEventUnbind  uint8 = 1
	ffsEventEnable  uint8 = 2
	ffsEventDisable uint8 = 3
	ffsEventSetup   uint8 = 4
	ffsEventSuspend uint8 = 5
	ffsEventResume  uint8 = 6

	usbDirIn           uint8 = 0x80
	usbDtInterface     uint8 = 0x04
	usbDtEndpoint      uint8 = 0x05
	usbEpXferBulk      uint8 = 0x02
	usbInterfaceVendor uint8 = 0xFF
	ffsDisplayStringName     = "PineaCAM GUD Display"

	// ep1ReadBufSize must be a multiple of the HS bulk wMaxPacketSize (512B)
	// so DWC3 FunctionFS reads never fail with EOVERFLOW on small headers.
	// Start at 32 KiB (64x512B) to minimize inter-URB gaps in synchronous
	// FunctionFS reads, and adaptively step down on ENOMEM down to 4 KiB.
	ep1ReadBufSize = 32 * 1024
	ep1MinBufSize  = 4 * 1024
)

// isTransientFFSError reports whether err is a recoverable USB FunctionFS
// transport reset/shutdown/stall/retry errno rather than a fatal device failure.
func isTransientFFSError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, errFFSZeroPacket) ||
		errors.Is(err, syscall.ESHUTDOWN) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EINTR) ||
		errors.Is(err, syscall.EAGAIN) ||
		errors.Is(err, syscall.ENODEV) ||
		errors.Is(err, syscall.ENOMEM)
}

var errFFSZeroPacket = errors.New("ffs ep1 zero-length/reset packet")

// ffsBulkReader wraps a live Linux FunctionFS bulk OUT endpoint file so that a
// 0-byte read (USB ZLP or cancelled/reset URB, which os.File reports as io.EOF)
// is treated as transient errFFSZeroPacket instead of exiting pinea-gud.
type ffsBulkReader struct {
	r io.Reader
}

func (r ffsBulkReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n == 0 && errors.Is(err, io.EOF) {
		return 0, errFFSZeroPacket
	}
	return n, err
}

func (r ffsBulkReader) rawFile() *os.File {
	f, _ := r.r.(*os.File)
	return f
}

// FFSDevice binds to a Linux USB FunctionFS mount and serves GUD and/or PNIB
// USB Bulk Display control and bulk OUT endpoints into a Framebuffer.
type FFSDevice struct {
	dir      string
	fb       *Framebuffer
	protocol Protocol

	mu                 sync.Mutex
	lastStatus         uint8
	pnibStatus         uint8
	detectedProtocol   Protocol
	enabled            bool
	loggedPNIBCount    int
	controllerEnable   bool
	displayEnable      bool
	pendingFormat      PixelFormat
	pendingWidth       int
	pendingHeight      int
	protoCh            chan struct{}
	enableCh           chan struct{}
}

// NewFFSDevice creates a FunctionFS display gadget handler in auto protocol mode.
func NewFFSDevice(ffsDir string, fb *Framebuffer) *FFSDevice {
	return NewFFSDeviceWithProtocol(ffsDir, fb, ProtocolAuto)
}

// NewFFSDeviceWithProtocol creates a FunctionFS display gadget handler pinned to
// auto, gud, or idd-bulk protocol mode.
func NewFFSDeviceWithProtocol(ffsDir string, fb *Framebuffer, protocol Protocol) *FFSDevice {
	if protocol == "" {
		protocol = ProtocolAuto
	}
	st := fb.Status()
	return &FFSDevice{
		dir:              ffsDir,
		fb:               fb,
		protocol:         protocol,
		lastStatus:       GUD_STATUS_OK,
		pnibStatus:       PNIBStatusNeedBaseline,
		detectedProtocol: protocol,
		enabled:          true,
		pendingFormat:    st.PixelFormat,
		pendingWidth:     st.Width,
		pendingHeight:    st.Height,
		protoCh:          make(chan struct{}, 1),
		enableCh:         make(chan struct{}, 1),
	}
}

// BuildFFSDescriptors constructs the usb_functionfs_descs_head_v2 payload with
// FS (64B) and HS (512B) vendor-specific descriptors and a single Bulk OUT EP.
func BuildFFSDescriptors() []byte {
	var body bytes.Buffer

	writeIntf := func() {
		body.Write([]byte{
			9,                  // bLength
			usbDtInterface,     // bDescriptorType
			0,                  // bInterfaceNumber
			0,                  // bAlternateSetting
			1,                  // bNumEndpoints
			usbInterfaceVendor, // bInterfaceClass = 0xFF
			0,                  // bInterfaceSubClass
			0,                  // bInterfaceProtocol
			1,                  // iInterface
		})
	}
	writeBulkOutEP := func(maxPacket uint16) {
		var ep [7]byte
		ep[0] = 7             // bLength (usb_endpoint_descriptor_no_audio)
		ep[1] = usbDtEndpoint // bDescriptorType
		ep[2] = 0x01          // bEndpointAddress (EP1 OUT)
		ep[3] = usbEpXferBulk // bmAttributes
		binary.LittleEndian.PutUint16(ep[4:6], maxPacket)
		ep[6] = 0 // bInterval
		body.Write(ep[:])
	}

	// FS descriptors (count = 2)
	writeIntf()
	writeBulkOutEP(64)

	// HS descriptors (count = 2)
	writeIntf()
	writeBulkOutEP(512)

	// Header: magic(4) + length(4) + flags(4) + fs_count(4) + hs_count(4) = 20 bytes
	totalLen := 20 + body.Len()
	out := make([]byte, 20, totalLen)
	binary.LittleEndian.PutUint32(out[0:4], ffsDescriptorsMagicV2)
	binary.LittleEndian.PutUint32(out[4:8], uint32(totalLen))
	binary.LittleEndian.PutUint32(out[8:12], ffsHasFSDesc|ffsHasHSDesc)
	binary.LittleEndian.PutUint32(out[12:16], 2) // fs_count
	binary.LittleEndian.PutUint32(out[16:20], 2) // hs_count
	out = append(out, body.Bytes()...)
	return out
}

// BuildFFSStrings constructs the usb_functionfs_strings_head payload.
func BuildFFSStrings() []byte {
	strBytes := append([]byte(ffsDisplayStringName), 0x00)
	// Header(16) + langID(2) + NUL-terminated string
	totalLen := 16 + 2 + len(strBytes)
	out := make([]byte, 18, totalLen)
	binary.LittleEndian.PutUint32(out[0:4], ffsStringsMagic)
	binary.LittleEndian.PutUint32(out[4:8], uint32(totalLen))
	binary.LittleEndian.PutUint32(out[8:12], 1) // str_count
	binary.LittleEndian.PutUint32(out[12:16], 1) // lang_count
	binary.LittleEndian.PutUint16(out[16:18], 0x0409)
	out = append(out, strBytes...)
	return out
}

// Run opens ep0, writes descriptors and strings, opens ep1, and processes
// FunctionFS events until ctx is cancelled or a fatal I/O error occurs.
func (d *FFSDevice) Run(ctx context.Context) error {
	ep0Path := filepath.Join(d.dir, "ep0")
	ep0, err := os.OpenFile(ep0Path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", ep0Path, err)
	}
	defer ep0.Close()

	if _, err := ep0.Write(BuildFFSDescriptors()); err != nil {
		return fmt.Errorf("write descriptors to %s: %w", ep0Path, err)
	}
	if _, err := ep0.Write(BuildFFSStrings()); err != nil {
		return fmt.Errorf("write strings to %s: %w", ep0Path, err)
	}

	ep1Path := filepath.Join(d.dir, "ep1")
	ep1, err := os.OpenFile(ep1Path, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", ep1Path, err)
	}
	defer ep1.Close()

	// Do not read ep1 until ffsEventEnable arrives from the host.
	d.setEnabled(false)

	// Close endpoints when context cancels so blocked kernel reads unblock cleanly.
	go func() {
		<-ctx.Done()
		_ = ep0.Close()
		_ = ep1.Close()
	}()

	bulkQueue := make(chan SetBufferReq, 4)
	bulkErrCh := make(chan error, 1)
	go func() {
		bulkErrCh <- d.runBulkLoop(ctx, ffsBulkReader{r: ep1}, bulkQueue)
	}()

	var eventBuf [12]byte
	for {
		if _, err := io.ReadFull(ep0, eventBuf[:]); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if isTransientFFSError(err) {
				log.Printf("pinea-gud: transient ep0 event read error: %v", err)
				time.Sleep(20 * time.Millisecond)
				continue
			}
			return fmt.Errorf("read ep0 event: %w", err)
		}

		evType := eventBuf[8]
		switch evType {
		case ffsEventBind:
			log.Printf("pinea-gud: ep0 event BIND")
		case ffsEventResume:
			log.Printf("pinea-gud: ep0 event RESUME")
		case ffsEventEnable:
			log.Printf("pinea-gud: ep0 event ENABLE")
			d.setPNIBStatus(PNIBStatusNeedBaseline)
			d.resetFirstFrameLog()
			d.fb.SetConnected(true)
			d.setEnabled(true)
		case ffsEventDisable, ffsEventUnbind, ffsEventSuspend:
			log.Printf("pinea-gud: ep0 event %s", ffsEventName(evType))
			d.setEnabled(false)
			d.setPNIBStatus(PNIBStatusNeedBaseline)
			d.resetFirstFrameLog()
			d.fb.SetConnected(false)
			d.resetAutoProtocol()
		case ffsEventSetup:
			reqType := eventBuf[0]
			req := eventBuf[1]
			wValue := binary.LittleEndian.Uint16(eventBuf[2:4])
			wIndex := binary.LittleEndian.Uint16(eventBuf[4:6])
			wLength := binary.LittleEndian.Uint16(eventBuf[6:8])
			if err := d.handleSetup(ctx, ep0, reqType, req, wValue, wIndex, wLength, bulkQueue); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if isTransientFFSError(err) {
					log.Printf("pinea-gud: transient ep0 setup error (req=0x%02x): %v", req, err)
					continue
				}
				return err
			}
		}

		select {
		case berr := <-bulkErrCh:
			if berr != nil && ctx.Err() == nil {
				return berr
			}
		default:
		}
	}
}

func ffsEventName(ev uint8) string {
	switch ev {
	case ffsEventBind:
		return "BIND"
	case ffsEventUnbind:
		return "UNBIND"
	case ffsEventEnable:
		return "ENABLE"
	case ffsEventDisable:
		return "DISABLE"
	case ffsEventSetup:
		return "SETUP"
	case ffsEventSuspend:
		return "SUSPEND"
	case ffsEventResume:
		return "RESUME"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", ev)
	}
}

func (d *FFSDevice) isEnabled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.enabled
}

func (d *FFSDevice) setEnabled(v bool) {
	d.mu.Lock()
	changed := d.enabled != v
	d.enabled = v
	d.mu.Unlock()
	if v && changed {
		select {
		case d.enableCh <- struct{}{}:
		default:
		}
	}
}

func (d *FFSDevice) resetFirstFrameLog() {
	d.mu.Lock()
	d.loggedPNIBCount = 0
	d.mu.Unlock()
}

func (d *FFSDevice) nextLoggedPNIBFrame() (int, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loggedPNIBCount++
	return d.loggedPNIBCount, d.loggedPNIBCount <= 15
}

func (d *FFSDevice) effectiveProtocol() Protocol {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.protocol != ProtocolAuto {
		return d.protocol
	}
	if d.detectedProtocol == "" {
		return ProtocolAuto
	}
	return d.detectedProtocol
}

func (d *FFSDevice) setDetectedProtocol(p Protocol) {
	d.mu.Lock()
	changed := false
	if d.protocol == ProtocolAuto && d.detectedProtocol != p {
		d.detectedProtocol = p
		changed = true
	}
	d.mu.Unlock()
	if p != "" && p != ProtocolAuto {
		d.fb.SetProtocol(string(p))
	}
	if changed {
		select {
		case d.protoCh <- struct{}{}:
		default:
		}
	}
}

func (d *FFSDevice) resetAutoProtocol() {
	d.mu.Lock()
	changed := false
	if d.protocol == ProtocolAuto && d.detectedProtocol != ProtocolAuto {
		d.detectedProtocol = ProtocolAuto
		changed = true
	}
	d.mu.Unlock()
	if changed {
		d.fb.SetProtocol(string(ProtocolAuto))
		select {
		case d.protoCh <- struct{}{}:
		default:
		}
	}
}

func (d *FFSDevice) waitEnableOrDelay(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-d.enableCh:
		return true
	case <-timer.C:
		return true
	}
}

var pnibMagicBytes = [4]byte{'P', 'N', 'I', 'B'}

// chunkedReader caps every Read(p) passed to Linux FunctionFS ep1 to at most
// maxChunk bytes (4 KiB = single order-0 page = 8x512B), preventing Go's
// bufio.Reader large-read bypass from triggering huge kmalloc() ENOMEM failures
// in drivers/usb/gadget/function/f_fs.c.
// ep1ChanReader feeds bytes from a dedicated ep1 reader goroutine into bufio.Reader,
// keeping FunctionFS ep1 reads decoupled from framebuffer blitting and JPEG encoding.
type ep1ChanReader struct {
	ch   <-chan ep1Chunk
	pool chan<- []byte
	cur  ep1Chunk
	off  int
}

type ep1Chunk struct {
	buf []byte
	n   int
	err error
}

func (r *ep1ChanReader) Read(p []byte) (int, error) {
	for {
		if r.off < r.cur.n {
			k := copy(p, r.cur.buf[r.off:r.cur.n])
			r.off += k
			if r.off >= r.cur.n && r.cur.buf != nil {
				select {
				case r.pool <- r.cur.buf:
				default:
				}
				r.cur.buf = nil
				r.cur.n = 0
				r.off = 0
			}
			return k, nil
		}
		if r.cur.err != nil {
			err := r.cur.err
			r.cur.err = nil
			return 0, err
		}
		chunk, ok := <-r.ch
		if !ok {
			return 0, io.EOF
		}
		r.cur = chunk
		r.off = 0
	}
}

func (r *ep1ChanReader) ResetCurrent() {
	if r.cur.buf != nil {
		select {
		case r.pool <- r.cur.buf:
		default:
		}
		r.cur.buf = nil
	}
	r.cur.n = 0
	r.cur.err = nil
	r.off = 0
}

func syncToPNIBMagic(br *bufio.Reader) error {
	for {
		win, err := br.Peek(4)
		if len(win) == 4 && win[0] == 'P' && win[1] == 'N' && win[2] == 'I' && win[3] == 'B' {
			return nil
		}
		if err != nil {
			return err
		}
		if idx := bytes.IndexByte(win[1:], 'P'); idx >= 0 {
			_, _ = br.Discard(idx + 1)
		} else {
			_, _ = br.Discard(len(win))
		}
	}
}

func (d *FFSDevice) runEP1Pump(ctx context.Context, ep1 io.Reader, out chan<- ep1Chunk, pool chan []byte) {
	defer close(out)
	if fp, ok := ep1.(interface{ rawFile() *os.File }); ok {
		if f := fp.rawFile(); f != nil {
			if handled, err := d.runEP1AIOPump(ctx, f, out, pool, true); handled {
				return
			} else if err != nil {
				log.Printf("pinea-gud: ep1 AIO unavailable (%v), falling back to sync read", err)
			}
		}
	}
	maxChunk := ep1ReadBufSize
	zeroBurst := 0
	for {
		if ctx.Err() != nil {
			return
		}
		if !d.isEnabled() {
			zeroBurst = 0
			select {
			case <-ctx.Done():
				return
			case <-d.enableCh:
				continue
			}
		}

		var buf []byte
		select {
		case buf = <-pool:
		default:
			buf = make([]byte, ep1ReadBufSize)
		}
		if len(buf) > maxChunk {
			buf = buf[:maxChunk]
		}
		clear(buf)
		n, err := ep1.Read(buf)
		if err != nil {
			select {
			case pool <- buf[:cap(buf)]:
			default:
			}
			if errors.Is(err, syscall.ENOMEM) && maxChunk > ep1MinBufSize {
				next := maxChunk / 2
				if next < ep1MinBufSize {
					next = ep1MinBufSize
				}
				log.Printf("pinea-gud: ep1.Read(%d) ENOMEM, stepping chunk size down to %d", len(buf), next)
				maxChunk = next
			}
			select {
			case out <- ep1Chunk{err: err}:
			case <-ctx.Done():
				return
			}
			if isTransientFFSError(err) {
				if errors.Is(err, errFFSZeroPacket) && d.isEnabled() && zeroBurst < 3 {
					zeroBurst++
					continue
				}
				if errors.Is(err, errFFSZeroPacket) {
					zeroBurst++
				} else {
					zeroBurst = 0
				}
				if !d.waitEnableOrDelay(ctx, 25*time.Millisecond) {
					return
				}
				continue
			}
			return
		}
		if n > 0 {
			zeroBurst = 0
			select {
			case out <- ep1Chunk{buf: buf, n: n}:
			case <-ctx.Done():
				return
			}
		} else {
			select {
			case pool <- buf[:cap(buf)]:
			default:
			}
		}
	}
}

func (d *FFSDevice) runBulkLoop(ctx context.Context, ep1 io.Reader, queue <-chan SetBufferReq) error {
	// Always read EP1 in 32 KiB (stepping down to 4 KiB on ENOMEM) chunks on a
	// dedicated pump goroutine so DWC3 never hits EOVERFLOW, f_fs.c never hits
	// ENOMEM, and framebuffer/JPEG work never stalls EP1 URB re-submission.
	const pumpSlots = 16
	chunkCh := make(chan ep1Chunk, pumpSlots)
	pool := make(chan []byte, pumpSlots)
	for i := 0; i < 8; i++ {
		pool <- make([]byte, ep1ReadBufSize)
	}
	go d.runEP1Pump(ctx, ep1, chunkCh, pool)

	cr := &ep1ChanReader{ch: chunkCh, pool: pool}
	br := bufio.NewReaderSize(cr, ep1ReadBufSize)
	var scratch []byte
	resyncing := false
	baselineRejectLogged := false

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		proto := d.effectiveProtocol()
		switch proto {
		case ProtocolAuto:
			if len(queue) > 0 {
				d.setDetectedProtocol(ProtocolGUD)
				continue
			}
			b, err := br.Peek(4)
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, os.ErrClosed) {
					return nil
				}
				if isTransientFFSError(err) {
					log.Printf("pinea-gud: transient ep1 peek error (resetting buffer): %v", err)
					cr.ResetCurrent()
					br.Reset(cr)
					continue
				}
				return fmt.Errorf("peek ep1 bulk stream: %w", err)
			}
			if d.effectiveProtocol() != ProtocolAuto {
				continue
			}
			if len(queue) > 0 {
				d.setDetectedProtocol(ProtocolGUD)
			} else if len(b) >= 4 && binary.LittleEndian.Uint32(b[:4]) == PNIBMagic {
				d.setDetectedProtocol(ProtocolIDDBulk)
			} else {
				d.setDetectedProtocol(ProtocolGUD)
			}

		case ProtocolIDDBulk:
			hdr, buf, err := ReadPNIBFrame(br, scratch)
			scratch = buf
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, os.ErrClosed) {
					return nil
				}
				if isTransientFFSError(err) {
					log.Printf("pinea-gud: transient ep1 PNIB read error (resetting buffer): %v", err)
					cr.ResetCurrent()
					br.Reset(cr)
					resyncing = false
					continue
				}
				if errors.Is(err, ErrPNIBInvalidHeader) || errors.Is(err, ErrInvalidPayload) || errors.Is(err, ErrOutOfBounds) {
					if !resyncing {
						peekHex, _ := br.Peek(32)
						log.Printf("pinea-gud: invalid PNIB frame (scanning for PNIB magic, buffered=%d, next32=%x): %v", br.Buffered(), peekHex, err)
						resyncing = true
					}
					d.setPNIBStatus(PNIBStatusNeedBaseline)
					if serr := syncToPNIBMagic(br); serr != nil {
						if ctx.Err() != nil || errors.Is(serr, os.ErrClosed) {
							return nil
						}
						if isTransientFFSError(serr) {
							cr.ResetCurrent()
							br.Reset(cr)
							resyncing = false
							continue
						}
						return fmt.Errorf("resync ep1 PNIB stream: %w", serr)
					}
					continue
				}
				return fmt.Errorf("read ep1 PNIB frame: %w", err)
			}
			if resyncing {
				log.Printf("pinea-gud: resynced PNIB stream (epoch=%d seq=%d)", hdr.ConnectionEpoch, hdr.FrameSeq)
				resyncing = false
			}
			if err := d.fb.ApplyPNIBFrame(hdr, scratch); err != nil {
				if errors.Is(err, ErrBaselineIncomplete) {
					if !baselineRejectLogged {
						log.Printf("pinea-gud: ApplyPNIBFrame rejected (suppressing repeats until next baseline): %v", err)
						baselineRejectLogged = true
					}
					d.setPNIBStatus(PNIBStatusNeedBaseline)
				} else {
					log.Printf("pinea-gud: ApplyPNIBFrame rejected: %v", err)
					if errors.Is(err, ErrPNIBStaleEpoch) {
						d.setPNIBStatus(PNIBStatusNeedBaseline)
					} else {
						d.setPNIBStatus(PNIBStatusInvalid)
					}
				}
				continue
			}
			baselineRejectLogged = false
			if n, shouldLog := d.nextLoggedPNIBFrame(); shouldLog {
				log.Printf("pinea-gud: PNIB frame #%d ingested (epoch=%d seq=%d rect=(%d,%d %dx%d) display=%dx%d flags=0x%04x payload=%dB buffered=%dB)",
					n, hdr.ConnectionEpoch, hdr.FrameSeq, hdr.X, hdr.Y, hdr.W, hdr.H, hdr.DisplayW, hdr.DisplayH, hdr.Flags, hdr.PayloadLen, br.Buffered())
			}
			d.setPNIBStatus(PNIBStatusOK)

		default: // ProtocolGUD
			var req SetBufferReq
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-d.protoCh:
				continue
			case req = <-queue:
			}

			payloadLen := int(req.Length)
			if req.Compression&GUD_COMPRESSION_LZ4 != 0 {
				payloadLen = int(req.CompressedLength)
			}
			if payloadLen <= 0 || payloadLen > MaxBufferBytes {
				d.setStatus(GUD_STATUS_INVALID_PARAMETER)
				continue
			}
			if cap(scratch) < payloadLen {
				scratch = make([]byte, payloadLen)
			} else {
				scratch = scratch[:payloadLen]
			}
			if _, err := io.ReadFull(br, scratch); err != nil {
				if ctx.Err() != nil || errors.Is(err, os.ErrClosed) {
					return nil
				}
				if isTransientFFSError(err) {
					log.Printf("pinea-gud: transient ep1 GUD read error (resetting buffer): %v", err)
					cr.ResetCurrent()
					br.Reset(cr)
					d.setStatus(GUD_STATUS_ERROR)
					continue
				}
				return fmt.Errorf("read ep1 bulk payload (%d bytes): %w", payloadLen, err)
			}
			if err := d.fb.ApplyBuffer(req, scratch); err != nil {
				log.Printf("pinea-gud: ApplyBuffer rejected: %v", err)
				d.setStatus(GUD_STATUS_INVALID_PARAMETER)
				continue
			}
			d.setStatus(GUD_STATUS_OK)
		}
	}
}

func (d *FFSDevice) handleSetup(
	ctx context.Context,
	ep0 io.ReadWriter,
	reqType, req uint8,
	wValue, wIndex, wLength uint16,
	bulkQueue chan<- SetBufferReq,
) error {
	isIn := reqType&usbDirIn != 0
	if isIn {
		resp, ok := d.handleControlIn(req, wValue, wIndex)
		if !ok {
			return stallEP0(ep0, true)
		}
		if len(resp) > int(wLength) {
			resp = resp[:wLength]
		}
		_, err := ep0.Write(resp)
		return err
	}

	var data []byte
	if wLength > 0 {
		if wLength > 4096 {
			return stallEP0(ep0, false)
		}
		data = make([]byte, wLength)
		if _, err := io.ReadFull(ep0, data); err != nil {
			return err
		}
	} else {
		// Acknowledge zero-length OUT status stage via 0-byte read.
		var zero [0]byte
		if _, err := ep0.Read(zero[:]); err != nil {
			return err
		}
	}

	if !d.handleControlOut(ctx, req, wValue, data, bulkQueue) {
		if wLength == 0 {
			return stallEP0(ep0, false)
		}
		d.setStatus(GUD_STATUS_INVALID_PARAMETER)
	}
	return nil
}

func stallEP0(ep0 io.ReadWriter, isIn bool) error {
	var zero [0]byte
	if isIn {
		_, err := ep0.Read(zero[:])
		return err
	}
	_, err := ep0.Write(zero[:])
	return err
}

func (d *FFSDevice) handleControlIn(req uint8, wValue, wIndex uint16) ([]byte, bool) {
	st := d.fb.Status()
	switch req {
	case PNIBReqGetDescriptor:
		if d.protocol == ProtocolGUD {
			return nil, false
		}
		log.Printf("pinea-gud: ep0 PNIB_REQ_GET_DESCRIPTOR (epoch=%d)", st.ConnectionEpoch)
		desc := PNIBDescriptor{
			Magic:           PNIBMagic,
			Version:         PNIBVersion,
			MaxWidth:        1920,
			MaxHeight:       1080,
			PreferredWidth:  1280,
			PreferredHeight: 720,
			SupportedFlags:  PNIBSupportedFlags,
			MaxPayloadBytes: PNIBMaxPayloadBytes,
			ConnectionEpoch: uint32(st.ConnectionEpoch),
		}
		return desc.Encode(), true

	case PNIBReqGetStatus:
		if d.protocol == ProtocolGUD {
			return nil, false
		}
		var baseline uint8
		if st.BaselineComplete {
			baseline = 1
		}
		statusCode := d.getPNIBStatus()
		if !st.BaselineComplete && statusCode == PNIBStatusOK {
			statusCode = PNIBStatusNeedBaseline
		}
		ps := PNIBStatus{
			ConnectionEpoch:  uint32(st.ConnectionEpoch),
			LastFrameSeq:     uint32(st.FrameSeq),
			Width:            uint16(st.Width),
			Height:           uint16(st.Height),
			BaselineComplete: baseline,
			StatusCode:       statusCode,
			DesiredTopology:  st.DisplayConfig.DesiredTopology,
			ConfigSeq:        st.DisplayConfig.ConfigSeq,
		}
		return ps.Encode(), true

	case PNIBReqGetConfig:
		if d.protocol == ProtocolGUD {
			return nil, false
		}
		return st.DisplayConfig.Encode(), true
	}

	if d.protocol == ProtocolIDDBulk {
		return nil, false
	}

	switch req {
	case GUD_REQ_GET_STATUS:
		d.mu.Lock()
		s := d.lastStatus
		d.mu.Unlock()
		return []byte{s}, true

	case GUD_REQ_GET_DESCRIPTOR:
		desc := DisplayDescriptor{
			Magic:         GUD_DISPLAY_MAGIC,
			Version:       GUD_PROTOCOL_VER,
			Flags:         0,
			Compression:   GUD_COMPRESSION_LZ4,
			MaxBufferSize: MaxBufferBytes,
			MinWidth:      320,
			MaxWidth:      MaxFrameWidth,
			MinHeight:     240,
			MaxHeight:     MaxFrameHeight,
		}
		return desc.Encode(), true

	case GUD_REQ_GET_FORMATS:
		return []byte{
			uint8(GUD_PIXEL_FORMAT_RGB565),
			uint8(GUD_PIXEL_FORMAT_XRGB8888),
			uint8(GUD_PIXEL_FORMAT_RGB888),
		}, true

	case GUD_REQ_GET_PROPERTIES:
		return nil, true

	case GUD_REQ_GET_CONNECTORS:
		conn := ConnectorDescriptor{
			ConnectorType: GUD_CONNECTOR_TYPE_HDMIA,
			Flags:         GUD_CONNECTOR_FLAGS_POLL_STATUS,
		}
		return conn.Encode(), true

	case GUD_REQ_GET_CONNECTOR_PROPERTIES:
		return nil, true

	case GUD_REQ_GET_CONNECTOR_TV_MODE_VALUES:
		return nil, false

	case GUD_REQ_GET_CONNECTOR_STATUS:
		if wValue != 0 {
			return nil, false
		}
		return []byte{GUD_CONNECTOR_STATUS_CONNECTED}, true

	case GUD_REQ_GET_CONNECTOR_MODES:
		if wValue != 0 {
			return nil, false
		}
		return EncodeDisplayModes(StandardDisplayModes(st.Width, st.Height)), true

	case GUD_REQ_GET_CONNECTOR_EDID:
		if wValue != 0 {
			return nil, false
		}
		return BuildEDID(st.Width, st.Height), true

	default:
		_ = wIndex
		return nil, false
	}
}

func (d *FFSDevice) handleControlOut(ctx context.Context, req uint8, wValue uint16, data []byte, bulkQueue chan<- SetBufferReq) bool {
	switch req {
	case PNIBReqSetMode:
		if d.protocol == ProtocolGUD {
			return false
		}
		modeReq, err := DecodePNIBSetModeReq(data)
		if err != nil {
			d.setPNIBStatus(PNIBStatusInvalid)
			return false
		}
		if err := d.fb.SetPNIBMode(int(modeReq.Width), int(modeReq.Height), modeReq.FormatFlags, uint64(modeReq.ConnectionEpoch)); err != nil {
			d.setPNIBStatus(PNIBStatusInvalid)
			return false
		}
		d.setPNIBStatus(PNIBStatusNeedBaseline)
		d.resetFirstFrameLog()
		d.setDetectedProtocol(ProtocolIDDBulk)
		log.Printf("pinea-gud: ep0 PNIB_REQ_SET_MODE (%dx%d@%dHz fmt=0x%04x epoch=%d)",
			modeReq.Width, modeReq.Height, modeReq.RefreshHz, modeReq.FormatFlags, d.fb.Status().ConnectionEpoch)
		return true

	case PNIBReqResync:
		if d.protocol == ProtocolGUD {
			return false
		}
		var reqEpoch uint64
		if len(data) >= 4 {
			reqEpoch = uint64(binary.LittleEndian.Uint32(data[0:4]))
		} else if len(data) != 0 {
			d.setPNIBStatus(PNIBStatusInvalid)
			return false
		}
		newEpoch := d.fb.ResyncWithEpoch(reqEpoch)
		d.setPNIBStatus(PNIBStatusNeedBaseline)
		d.resetFirstFrameLog()
		d.setDetectedProtocol(ProtocolIDDBulk)
		log.Printf("pinea-gud: ep0 PNIB_REQ_RESYNC (epoch=%d)", newEpoch)
		return true
	}

	if d.protocol == ProtocolIDDBulk {
		return false
	}

	switch req {
	case GUD_REQ_SET_CONNECTOR_FORCE_DETECT:
		return true

	case GUD_REQ_SET_BUFFER:
		bufReq, err := DecodeSetBufferReq(data)
		if err != nil {
			d.setStatus(GUD_STATUS_INVALID_PARAMETER)
			return false
		}
		d.setDetectedProtocol(ProtocolGUD)
		select {
		case bulkQueue <- bufReq:
			return true
		case <-ctx.Done():
			return false
		}

	case GUD_REQ_SET_STATE_CHECK:
		state, err := DecodeStateReq(data)
		if err != nil {
			d.setStatus(GUD_STATUS_INVALID_PARAMETER)
			return false
		}
		if _, ok := state.Format.BytesPerPixel(); !ok || state.Mode.HDisplay == 0 || state.Mode.VDisplay == 0 {
			d.setStatus(GUD_STATUS_INVALID_PARAMETER)
			return false
		}
		d.mu.Lock()
		d.pendingFormat = state.Format
		d.pendingWidth = int(state.Mode.HDisplay)
		d.pendingHeight = int(state.Mode.VDisplay)
		d.lastStatus = GUD_STATUS_OK
		d.mu.Unlock()
		return true

	case GUD_REQ_SET_STATE_COMMIT:
		if len(data) >= StateReqMinSize {
			state, err := DecodeStateReq(data)
			if err != nil {
				d.setStatus(GUD_STATUS_INVALID_PARAMETER)
				return false
			}
			if err := d.fb.SetMode(int(state.Mode.HDisplay), int(state.Mode.VDisplay), state.Format); err != nil {
				d.setStatus(GUD_STATUS_INVALID_PARAMETER)
				return false
			}
		} else {
			d.mu.Lock()
			w, h, fmtCode := d.pendingWidth, d.pendingHeight, d.pendingFormat
			d.mu.Unlock()
			if err := d.fb.SetMode(w, h, fmtCode); err != nil {
				d.setStatus(GUD_STATUS_INVALID_PARAMETER)
				return false
			}
		}
		d.setDetectedProtocol(ProtocolGUD)
		d.setStatus(GUD_STATUS_OK)
		return true

	case GUD_REQ_SET_CONTROLLER_ENABLE:
		if len(data) < 1 {
			return false
		}
		d.mu.Lock()
		d.controllerEnable = data[0] != 0
		d.mu.Unlock()
		d.fb.SetConnected(data[0] != 0)
		d.setStatus(GUD_STATUS_OK)
		return true

	case GUD_REQ_SET_DISPLAY_ENABLE:
		if len(data) < 1 {
			return false
		}
		d.mu.Lock()
		d.displayEnable = data[0] != 0
		d.mu.Unlock()
		d.setStatus(GUD_STATUS_OK)
		return true

	default:
		_ = wValue
		return false
	}
}

func (d *FFSDevice) setStatus(status uint8) {
	d.mu.Lock()
	d.lastStatus = status
	d.mu.Unlock()
}

func (d *FFSDevice) setPNIBStatus(status uint8) {
	d.mu.Lock()
	d.pnibStatus = status
	d.mu.Unlock()
}

func (d *FFSDevice) getPNIBStatus() uint8 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pnibStatus
}
