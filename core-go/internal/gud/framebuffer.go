package gud

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"sync"
	"time"
)

const (
	// MaxFrameWidth and MaxFrameHeight bound display allocations.
	MaxFrameWidth  = 4096
	MaxFrameHeight = 4096
	// MaxBufferBytes caps single GUD payload allocations (32 MiB).
	MaxBufferBytes = 32 << 20
)

var (
	ErrOutOfBounds        = errors.New("gud: dirty rect out of bounds")
	ErrUnsupportedFormat  = errors.New("gud: unsupported pixel format")
	ErrInvalidPayload     = errors.New("gud: invalid buffer payload")
	ErrNoFrame            = errors.New("gud: no frame available")
	ErrDisconnected       = errors.New("disconnected")
	ErrBaselineIncomplete = errors.New("baseline_incomplete")
)

// FrameSnapshot captures metadata and cached JPEG bytes for HTTP delivery.
type FrameSnapshot struct {
	JPEG             []byte
	Width            int
	Height           int
	Timestamp        float64
	ConnectionEpoch  uint64
	BaselineComplete bool
	FrameSeq         uint64
}

// FrameStatus captures current framebuffer state for /status.
type FrameStatus struct {
	Connected        bool
	ConnectionEpoch  uint64
	BaselineComplete bool
	FrameSeq         uint64
	Mode             string
	Protocol         string
	Width            int
	Height           int
	PixelFormat      PixelFormat
	Frames           int64
	LastFrameTS      float64
	DisplayConfig    PNIBDisplayConfig
}

// DisplayConfigUpdate specifies partial or full updates to desired host display
// negotiation parameters. Nil fields preserve the existing setting.
type DisplayConfigUpdate struct {
	DesiredWidth     *int
	DesiredHeight    *int
	DesiredRefreshHz *int
	StreamMaxWidth   *int
	StreamMaxHeight  *int
	MaxRefreshHz     *int
	DesiredTopology  *uint8
}

// Framebuffer maintains a reusable RGBA backing buffer and throttled JPEG cache.
type Framebuffer struct {
	mu sync.Mutex

	rgba        *image.RGBA
	decompBuf   []byte
	jpegBuf     bytes.Buffer
	jpegCache   []byte
	jpegWidth   int
	jpegHeight  int
	jpegTS      float64
	dirty       bool
	rgbaStale   bool
	lastEncode  time.Time
	encodeEvery time.Duration

	width            int
	height           int
	pixelFormat      PixelFormat
	jpegQuality      int
	connected        bool
	connectionEpoch  uint64
	baselineComplete bool
	frameSeq         uint64
	mode             string
	protocol         string
	frames           int64
	lastFrameTS      float64
	displayConfig    PNIBDisplayConfig
}

// NewFramebuffer constructs a Framebuffer initialized to the given dimensions.
func NewFramebuffer(width, height, jpegQuality int, mode string) *Framebuffer {
	if width <= 0 {
		width = 1280
	}
	if height <= 0 {
		height = 720
	}
	if width > MaxFrameWidth {
		width = MaxFrameWidth
	}
	if height > MaxFrameHeight {
		height = MaxFrameHeight
	}
	if jpegQuality < 1 {
		jpegQuality = 1
	} else if jpegQuality > 100 {
		jpegQuality = 100
	}
	if mode == "" {
		mode = "ffs"
	}
	proto := string(ProtocolAuto)

	fb := &Framebuffer{
		width:       width,
		height:      height,
		pixelFormat: GUD_PIXEL_FORMAT_RGB565,
		jpegQuality: jpegQuality,
		mode:        mode,
		protocol:    proto,
		encodeEvery: 150 * time.Millisecond,
		rgba:        image.NewRGBA(image.Rect(0, 0, width, height)),
		displayConfig: PNIBDisplayConfig{
			DesiredWidth:     1920,
			DesiredHeight:    1080,
			DesiredRefreshHz: 60,
			StreamMaxWidth:   1280,
			StreamMaxHeight:  720,
			DesiredTopology:  PNIBTopologyClone,
			ConfigSeq:        1,
			MaxRefreshHz:     60,
		},
	}
	fb.clearOpaqueBlackLocked()
	return fb
}

func (fb *Framebuffer) clearOpaqueBlackLocked() {
	pix := fb.rgba.Pix
	for i := 0; i < len(pix); i += 4 {
		pix[i] = 0
		pix[i+1] = 0
		pix[i+2] = 0
		pix[i+3] = 255
	}
}

func (fb *Framebuffer) invalidateBaselineLocked(bumpEpoch bool) {
	if bumpEpoch {
		fb.connectionEpoch++
	}
	fb.baselineComplete = false
	fb.frameSeq = 0
	fb.jpegCache = nil
	fb.jpegWidth = 0
	fb.jpegHeight = 0
	fb.jpegTS = 0
	fb.dirty = false
	fb.rgbaStale = false
	fb.clearOpaqueBlackLocked()
}

// SetEncodeInterval adjusts the minimum interval between automatic JPEG encodes.
func (fb *Framebuffer) SetEncodeInterval(d time.Duration) {
	fb.mu.Lock()
	fb.encodeEvery = d
	fb.mu.Unlock()
}

// SetProtocol updates the active USB display protocol name reported by /status.
func (fb *Framebuffer) SetProtocol(protocol string) {
	if protocol == "" {
		return
	}
	fb.mu.Lock()
	fb.protocol = protocol
	fb.mu.Unlock()
}

// DisplayConfig returns a copy of the desired USB display negotiation config.
func (fb *Framebuffer) DisplayConfig() PNIBDisplayConfig {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.displayConfig
}

// SetDisplayConfig validates and applies partial or full display config updates
// and bumps ConfigSeq monotonically within 1..255.
func (fb *Framebuffer) SetDisplayConfig(upd DisplayConfigUpdate) (PNIBDisplayConfig, error) {
	fb.mu.Lock()
	defer fb.mu.Unlock()

	next := fb.displayConfig
	if upd.DesiredWidth != nil {
		w := *upd.DesiredWidth
		if w != 0 && (w < 640 || w > 3840) {
			return PNIBDisplayConfig{}, fmt.Errorf("%w: desired width %d must be 0 or 640..3840", ErrOutOfBounds, w)
		}
		next.DesiredWidth = uint16(w)
	}
	if upd.DesiredHeight != nil {
		h := *upd.DesiredHeight
		if h != 0 && (h < 480 || h > 2160) {
			return PNIBDisplayConfig{}, fmt.Errorf("%w: desired height %d must be 0 or 480..2160", ErrOutOfBounds, h)
		}
		next.DesiredHeight = uint16(h)
	}
	if upd.DesiredRefreshHz != nil {
		hz := *upd.DesiredRefreshHz
		if hz != 0 && (hz < 10 || hz > 120) {
			return PNIBDisplayConfig{}, fmt.Errorf("%w: desired refresh_hz %d must be 0 or 10..120", ErrOutOfBounds, hz)
		}
		next.DesiredRefreshHz = uint16(hz)
	}
	if upd.DesiredTopology != nil {
		if *upd.DesiredTopology > PNIBTopologyInternal {
			return PNIBDisplayConfig{}, fmt.Errorf("%w: invalid topology code %d", ErrInvalidPayload, *upd.DesiredTopology)
		}
		next.DesiredTopology = *upd.DesiredTopology
	}
	if upd.StreamMaxWidth != nil {
		sw := *upd.StreamMaxWidth
		if sw <= 0 {
			sw = 1280
		} else if sw < 320 {
			sw = 320
		} else if sw > MaxFrameWidth {
			sw = MaxFrameWidth
		}
		next.StreamMaxWidth = uint16(sw)
	} else if next.StreamMaxWidth == 0 {
		next.StreamMaxWidth = 1280
	}
	if upd.StreamMaxHeight != nil {
		sh := *upd.StreamMaxHeight
		if sh <= 0 {
			sh = 720
		} else if sh < 240 {
			sh = 240
		} else if sh > MaxFrameHeight {
			sh = MaxFrameHeight
		}
		next.StreamMaxHeight = uint16(sh)
	} else if next.StreamMaxHeight == 0 {
		next.StreamMaxHeight = 720
	}
	if upd.MaxRefreshHz != nil {
		mhz := *upd.MaxRefreshHz
		if mhz <= 0 {
			mhz = 60
		} else if mhz < 10 {
			mhz = 10
		} else if mhz > 120 {
			mhz = 120
		}
		next.MaxRefreshHz = uint16(mhz)
	} else if next.MaxRefreshHz == 0 {
		next.MaxRefreshHz = 60
	}

	seq := int(fb.displayConfig.ConfigSeq)
	next.ConfigSeq = uint8((seq % 255) + 1)
	next.Reserved = 0
	fb.displayConfig = next
	return next, nil
}

// SetConnected updates the USB connection state. Every connect or disconnect
// transition increments ConnectionEpoch, clears BaselineComplete, and purges
// any stale pre-disconnect JPEG cache.
func (fb *Framebuffer) SetConnected(connected bool) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.connected == connected {
		return
	}
	fb.connected = connected
	fb.invalidateBaselineLocked(true)
}

// Resync increments ConnectionEpoch, clears BaselineComplete and any stale
// cached JPEG frame, and awaits the next full-frame baseline update.
func (fb *Framebuffer) Resync() uint64 {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.invalidateBaselineLocked(true)
	return fb.connectionEpoch
}

// InvalidateBaseline clears BaselineComplete and any stale cached JPEG frame
// without advancing ConnectionEpoch (used for stream magic resync).
func (fb *Framebuffer) InvalidateBaseline() {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.invalidateBaselineLocked(false)
}

// SetMode updates the active display dimensions and pixel format, incrementing
// ConnectionEpoch and resetting BaselineComplete until a full frame arrives.
func (fb *Framebuffer) SetMode(width, height int, format PixelFormat) error {
	if width <= 0 || height <= 0 || width > MaxFrameWidth || height > MaxFrameHeight {
		return fmt.Errorf("%w: %dx%d", ErrOutOfBounds, width, height)
	}
	if _, ok := format.BytesPerPixel(); !ok {
		return fmt.Errorf("%w: %s", ErrUnsupportedFormat, format)
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()

	if fb.width != width || fb.height != height {
		fb.width = width
		fb.height = height
		fb.rgba = image.NewRGBA(image.Rect(0, 0, width, height))
	}
	fb.pixelFormat = format
	fb.invalidateBaselineLocked(true)
	return nil
}

// ApplyBuffer validates and applies a GUD dirty rectangle update, decompressing
// LZ4 if requested and updating the cached JPEG when the throttle permits.
// BaselineComplete becomes true only when a full-frame update covering
// (0, 0, width, height) is applied.
func (fb *Framebuffer) ApplyBuffer(req SetBufferReq, payload []byte) error {
	if req.Width == 0 || req.Height == 0 {
		return fmt.Errorf("%w: zero dimension", ErrOutOfBounds)
	}
	if req.Compression&^GUD_COMPRESSION_LZ4 != 0 {
		return fmt.Errorf("%w: unsupported compression 0x%02x", ErrInvalidPayload, req.Compression)
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()

	x := uint64(req.X)
	y := uint64(req.Y)
	w := uint64(req.Width)
	h := uint64(req.Height)
	fw := uint64(fb.width)
	fh := uint64(fb.height)

	if x >= fw || y >= fh || w > fw-x || h > fh-y {
		return fmt.Errorf("%w: rect (%d,%d %dx%d) exceeds %dx%d",
			ErrOutOfBounds, req.X, req.Y, req.Width, req.Height, fb.width, fb.height)
	}

	bpp, ok := fb.pixelFormat.BytesPerPixel()
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnsupportedFormat, fb.pixelFormat)
	}

	rawLen := w * h * uint64(bpp)
	if rawLen == 0 || rawLen > MaxBufferBytes || uint64(req.Length) != rawLen {
		return fmt.Errorf("%w: expected length %d, got %d", ErrInvalidPayload, rawLen, req.Length)
	}

	var pixels []byte
	if req.Compression&GUD_COMPRESSION_LZ4 != 0 {
		if req.CompressedLength == 0 || uint64(req.CompressedLength) > uint64(len(payload)) {
			return fmt.Errorf("%w: compressed length %d exceeds payload %d",
				ErrInvalidPayload, req.CompressedLength, len(payload))
		}
		if cap(fb.decompBuf) < int(rawLen) {
			fb.decompBuf = make([]byte, int(rawLen))
		} else {
			fb.decompBuf = fb.decompBuf[:int(rawLen)]
		}
		n, err := DecompressLZ4Block(payload[:req.CompressedLength], fb.decompBuf)
		if err != nil {
			return err
		}
		if n != int(rawLen) {
			return fmt.Errorf("%w: lz4 decompressed %d bytes, expected %d", ErrInvalidPayload, n, rawLen)
		}
		pixels = fb.decompBuf
	} else {
		if uint64(len(payload)) < rawLen {
			return fmt.Errorf("%w: payload length %d < %d", ErrInvalidPayload, len(payload), rawLen)
		}
		pixels = payload[:rawLen]
	}

	fb.blitRectLocked(int(x), int(y), int(w), int(h), pixels)

	now := time.Now()
	fb.frames++
	fb.frameSeq++
	fb.lastFrameTS = float64(now.UnixNano()) / 1e9
	if req.X == 0 && req.Y == 0 && int(req.Width) == fb.width && int(req.Height) == fb.height {
		fb.baselineComplete = true
	}
	fb.dirty = true

	if fb.baselineComplete && (len(fb.jpegCache) == 0 || now.Sub(fb.lastEncode) >= fb.encodeEvery) {
		if err := fb.encodeJPEGLocked(now); err != nil {
			return err
		}
	}
	return nil
}

var rgb565ToRGBALUT [65536][4]byte

func init() {
	for v := 0; v < 65536; v++ {
		r5 := uint8((v >> 11) & 0x1F)
		g6 := uint8((v >> 5) & 0x3F)
		b5 := uint8(v & 0x1F)
		rgb565ToRGBALUT[v] = [4]byte{
			(r5 << 3) | (r5 >> 2),
			(g6 << 2) | (g6 >> 4),
			(b5 << 3) | (b5 >> 2),
			255,
		}
	}
}

// blitRectLocked copies GUD wire pixels into the backing RGBA buffer.
// DRM RGB888 and XRGB8888 are little-endian in memory: B, G, R[, X].
func (fb *Framebuffer) blitRectLocked(x, y, w, h int, src []byte) {
	stride := fb.rgba.Stride
	pix := fb.rgba.Pix

	switch fb.pixelFormat {
	case GUD_PIXEL_FORMAT_RGB565:
		srcOff := 0
		rowBytes := w * 2
		for row := 0; row < h; row++ {
			dstOff := (y+row)*stride + x*4
			srcRow := src[srcOff : srcOff+rowBytes]
			for col := 0; col < rowBytes; col += 2 {
				c := rgb565ToRGBALUT[uint16(srcRow[col])|(uint16(srcRow[col+1])<<8)]
				pix[dstOff] = c[0]
				pix[dstOff+1] = c[1]
				pix[dstOff+2] = c[2]
				pix[dstOff+3] = c[3]
				dstOff += 4
			}
			srcOff += rowBytes
		}
	case GUD_PIXEL_FORMAT_RGB888:
		srcOff := 0
		for row := 0; row < h; row++ {
			dstOff := (y+row)*stride + x*4
			for col := 0; col < w; col++ {
				pix[dstOff] = src[srcOff+2]
				pix[dstOff+1] = src[srcOff+1]
				pix[dstOff+2] = src[srcOff]
				pix[dstOff+3] = 255
				srcOff += 3
				dstOff += 4
			}
		}
	case GUD_PIXEL_FORMAT_XRGB8888:
		srcOff := 0
		for row := 0; row < h; row++ {
			dstOff := (y+row)*stride + x*4
			for col := 0; col < w; col++ {
				pix[dstOff] = src[srcOff+2]
				pix[dstOff+1] = src[srcOff+1]
				pix[dstOff+2] = src[srcOff]
				pix[dstOff+3] = 255
				srcOff += 4
				dstOff += 4
			}
		}
	}
}

func (fb *Framebuffer) encodeJPEGLocked(now time.Time) error {
	fb.jpegBuf.Reset()
	if err := jpeg.Encode(&fb.jpegBuf, fb.rgba, &jpeg.Options{Quality: fb.jpegQuality}); err != nil {
		return err
	}
	encoded := fb.jpegBuf.Bytes()
	if cap(fb.jpegCache) < len(encoded) {
		fb.jpegCache = make([]byte, len(encoded))
	} else {
		fb.jpegCache = fb.jpegCache[:len(encoded)]
	}
	copy(fb.jpegCache, encoded)
	fb.jpegWidth = fb.width
	fb.jpegHeight = fb.height
	fb.jpegTS = fb.lastFrameTS
	fb.lastEncode = now
	fb.dirty = false
	return nil
}

// FrameJPEG returns the latest cached JPEG frame only when connected and
// BaselineComplete is true, refreshing it if the throttle interval elapsed.
func (fb *Framebuffer) FrameJPEG() (FrameSnapshot, error) {
	fb.mu.Lock()
	defer fb.mu.Unlock()

	if !fb.connected {
		return FrameSnapshot{}, ErrDisconnected
	}
	if !fb.baselineComplete || fb.frames == 0 {
		return FrameSnapshot{}, ErrBaselineIncomplete
	}
	now := time.Now()
	if len(fb.jpegCache) == 0 || (fb.dirty && now.Sub(fb.lastEncode) >= fb.encodeEvery) {
		if err := fb.encodeJPEGLocked(now); err != nil {
			return FrameSnapshot{}, err
		}
	}
	out := make([]byte, len(fb.jpegCache))
	copy(out, fb.jpegCache)
	return FrameSnapshot{
		JPEG:             out,
		Width:            fb.jpegWidth,
		Height:           fb.jpegHeight,
		Timestamp:        fb.jpegTS,
		ConnectionEpoch:  fb.connectionEpoch,
		BaselineComplete: fb.baselineComplete,
		FrameSeq:         fb.frameSeq,
	}, nil
}

// Status returns a snapshot of the framebuffer status.
func (fb *Framebuffer) Status() FrameStatus {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return FrameStatus{
		Connected:        fb.connected,
		ConnectionEpoch:  fb.connectionEpoch,
		BaselineComplete: fb.baselineComplete,
		FrameSeq:         fb.frameSeq,
		Mode:             fb.mode,
		Protocol:         fb.protocol,
		Width:            fb.width,
		Height:           fb.height,
		PixelFormat:      fb.pixelFormat,
		Frames:           fb.frames,
		LastFrameTS:      fb.lastFrameTS,
		DisplayConfig:    fb.displayConfig,
	}
}

// PixelAt returns the RGBA color at (x, y) for inspection and testing.
func (fb *Framebuffer) PixelAt(x, y int) (color.RGBA, bool) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if x < 0 || y < 0 || x >= fb.width || y >= fb.height {
		return color.RGBA{}, false
	}
	return fb.rgba.RGBAAt(x, y), true
}
