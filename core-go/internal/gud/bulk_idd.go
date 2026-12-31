package gud

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"io"
	"time"
)

// PNIB USB Bulk Display Wire Protocol v1 constants.
// Must match host-bridge/windows/idd-usb-driver/protocol.h and
// host-bridge/macos/usb-display-driver/protocol.h byte-for-byte.
const (
	PNIBMagic           uint32 = 0x42494E50 // 'P','N','I','B' little-endian (50 4E 49 42)
	PNIBVersion         uint16 = 1
	PNIBHeaderSize             = 32
	PNIBDescriptorSize         = 32
	PNIBSetModeSize            = 12
	PNIBStatusSize             = 16
	PNIBDisplayConfigSize      = 16
	PNIBMaxPayloadBytes uint32 = 16 << 20 // 16777216 (16 MiB)
	PNIBMaxWidth        uint16 = 4096
	PNIBMaxHeight       uint16 = 4096

	PNIBFlagFullBaseline uint16 = 0x0001
	PNIBFlagLZ4          uint16 = 0x0002
	PNIBFlagJPEG         uint16 = 0x0004
	PNIBFlagRGB565       uint16 = 0x0008
	PNIBFlagXRGB8888     uint16 = 0x0010
	PNIBSupportedFlags   uint16 = 0x000F

	PNIBReqGetDescriptor uint8 = 0x70
	PNIBReqSetMode       uint8 = 0x71
	PNIBReqResync        uint8 = 0x72
	PNIBReqGetStatus     uint8 = 0x73
	PNIBReqGetConfig     uint8 = 0x74

	PNIBStatusOK           uint8 = 0
	PNIBStatusNeedBaseline uint8 = 1
	PNIBStatusInvalid      uint8 = 2
	PNIBStatusBusy         uint8 = 3

	PNIBTopologyUnchanged uint8 = 0
	PNIBTopologyClone     uint8 = 1
	PNIBTopologyExtend    uint8 = 2
	PNIBTopologyInternal  uint8 = 3
)

var (
	ErrPNIBInvalidHeader = errors.New("gud: invalid PNIB frame header")
	ErrPNIBStaleEpoch    = errors.New("gud: stale PNIB connection epoch")
)

// PNIBFrameHeader is the packed 32-byte little-endian bulk OUT frame header.
type PNIBFrameHeader struct {
	Magic           uint32
	Version         uint16
	Flags           uint16
	ConnectionEpoch uint32
	FrameSeq        uint32
	X               uint16
	Y               uint16
	W               uint16
	H               uint16
	DisplayW        uint16
	DisplayH        uint16
	PayloadLen      uint32
}

// Encode serializes PNIBFrameHeader into a 32-byte little-endian slice.
func (h PNIBFrameHeader) Encode() []byte {
	buf := make([]byte, PNIBHeaderSize)
	binary.LittleEndian.PutUint32(buf[0:4], h.Magic)
	binary.LittleEndian.PutUint16(buf[4:6], h.Version)
	binary.LittleEndian.PutUint16(buf[6:8], h.Flags)
	binary.LittleEndian.PutUint32(buf[8:12], h.ConnectionEpoch)
	binary.LittleEndian.PutUint32(buf[12:16], h.FrameSeq)
	binary.LittleEndian.PutUint16(buf[16:18], h.X)
	binary.LittleEndian.PutUint16(buf[18:20], h.Y)
	binary.LittleEndian.PutUint16(buf[20:22], h.W)
	binary.LittleEndian.PutUint16(buf[22:24], h.H)
	binary.LittleEndian.PutUint16(buf[24:26], h.DisplayW)
	binary.LittleEndian.PutUint16(buf[26:28], h.DisplayH)
	binary.LittleEndian.PutUint32(buf[28:32], h.PayloadLen)
	return buf
}

// DecodePNIBFrameHeader parses a 32-byte little-endian PNIBFrameHeader.
func DecodePNIBFrameHeader(b []byte) (PNIBFrameHeader, error) {
	if len(b) < PNIBHeaderSize {
		return PNIBFrameHeader{}, ErrShortBuffer
	}
	return PNIBFrameHeader{
		Magic:           binary.LittleEndian.Uint32(b[0:4]),
		Version:         binary.LittleEndian.Uint16(b[4:6]),
		Flags:           binary.LittleEndian.Uint16(b[6:8]),
		ConnectionEpoch: binary.LittleEndian.Uint32(b[8:12]),
		FrameSeq:        binary.LittleEndian.Uint32(b[12:16]),
		X:               binary.LittleEndian.Uint16(b[16:18]),
		Y:               binary.LittleEndian.Uint16(b[18:20]),
		W:               binary.LittleEndian.Uint16(b[20:22]),
		H:               binary.LittleEndian.Uint16(b[22:24]),
		DisplayW:        binary.LittleEndian.Uint16(b[24:26]),
		DisplayH:        binary.LittleEndian.Uint16(b[26:28]),
		PayloadLen:      binary.LittleEndian.Uint32(b[28:32]),
	}, nil
}

// Validate checks structural, bounds, flag, and payload length invariants.
func (h PNIBFrameHeader) Validate() error {
	if h.Magic != PNIBMagic {
		return fmt.Errorf("%w: bad magic 0x%08x", ErrPNIBInvalidHeader, h.Magic)
	}
	if h.Version != PNIBVersion {
		return fmt.Errorf("%w: unsupported version %d", ErrPNIBInvalidHeader, h.Version)
	}
	if h.FrameSeq == 0 {
		return fmt.Errorf("%w: frame_seq must be >= 1", ErrPNIBInvalidHeader)
	}
	if h.DisplayW == 0 || h.DisplayH == 0 || h.DisplayW > PNIBMaxWidth || h.DisplayH > PNIBMaxHeight {
		return fmt.Errorf("%w: invalid display size %dx%d", ErrOutOfBounds, h.DisplayW, h.DisplayH)
	}
	if h.W == 0 || h.H == 0 {
		return fmt.Errorf("%w: zero rect dimension", ErrOutOfBounds)
	}
	if uint32(h.X)+uint32(h.W) > uint32(h.DisplayW) || uint32(h.Y)+uint32(h.H) > uint32(h.DisplayH) {
		return fmt.Errorf("%w: rect (%d,%d %dx%d) exceeds %dx%d",
			ErrOutOfBounds, h.X, h.Y, h.W, h.H, h.DisplayW, h.DisplayH)
	}
	if h.PayloadLen == 0 || h.PayloadLen > PNIBMaxPayloadBytes {
		return fmt.Errorf("%w: invalid payload_len %d", ErrInvalidPayload, h.PayloadLen)
	}

	knownFlags := PNIBFlagFullBaseline | PNIBFlagLZ4 | PNIBFlagJPEG | PNIBFlagRGB565 | PNIBFlagXRGB8888
	if h.Flags&^knownFlags != 0 {
		return fmt.Errorf("%w: unknown flags 0x%04x", ErrPNIBInvalidHeader, h.Flags)
	}

	isJPEG := h.Flags&PNIBFlagJPEG != 0
	isLZ4 := h.Flags&PNIBFlagLZ4 != 0
	isRGB565 := h.Flags&PNIBFlagRGB565 != 0
	isXRGB := h.Flags&PNIBFlagXRGB8888 != 0

	if isJPEG && (isLZ4 || isRGB565 || isXRGB) {
		return fmt.Errorf("%w: FLAG_JPEG is mutually exclusive with LZ4/RGB565/XRGB8888", ErrPNIBInvalidHeader)
	}
	if isRGB565 && isXRGB {
		return fmt.Errorf("%w: FLAG_RGB565 and FLAG_XRGB8888 are mutually exclusive", ErrPNIBInvalidHeader)
	}
	if !isJPEG && !isRGB565 && !isXRGB {
		return fmt.Errorf("%w: missing pixel/image format flag in 0x%04x", ErrPNIBInvalidHeader, h.Flags)
	}
	if h.Flags&PNIBFlagFullBaseline != 0 {
		if h.X != 0 || h.Y != 0 || h.W != h.DisplayW || h.H != h.DisplayH {
			return fmt.Errorf("%w: FLAG_FULL_BASELINE must cover (0,0,%d,%d)",
				ErrOutOfBounds, h.DisplayW, h.DisplayH)
		}
	}
	return nil
}

// PNIBDescriptor represents the 32-byte EP0 PNIB_REQ_GET_DESCRIPTOR response.
type PNIBDescriptor struct {
	Magic           uint32
	Version         uint16
	MaxWidth        uint16
	MaxHeight       uint16
	PreferredWidth  uint16
	PreferredHeight uint16
	SupportedFlags  uint16
	MaxPayloadBytes uint32
	ConnectionEpoch uint32
	Reserved        [8]byte
}

// Encode serializes PNIBDescriptor into a 32-byte little-endian slice.
func (d PNIBDescriptor) Encode() []byte {
	buf := make([]byte, PNIBDescriptorSize)
	binary.LittleEndian.PutUint32(buf[0:4], d.Magic)
	binary.LittleEndian.PutUint16(buf[4:6], d.Version)
	binary.LittleEndian.PutUint16(buf[6:8], d.MaxWidth)
	binary.LittleEndian.PutUint16(buf[8:10], d.MaxHeight)
	binary.LittleEndian.PutUint16(buf[10:12], d.PreferredWidth)
	binary.LittleEndian.PutUint16(buf[12:14], d.PreferredHeight)
	binary.LittleEndian.PutUint16(buf[14:16], d.SupportedFlags)
	binary.LittleEndian.PutUint32(buf[16:20], d.MaxPayloadBytes)
	binary.LittleEndian.PutUint32(buf[20:24], d.ConnectionEpoch)
	copy(buf[24:32], d.Reserved[:])
	return buf
}

// DecodePNIBDescriptor parses a 32-byte PNIBDescriptor.
func DecodePNIBDescriptor(b []byte) (PNIBDescriptor, error) {
	if len(b) < PNIBDescriptorSize {
		return PNIBDescriptor{}, ErrShortBuffer
	}
	var res PNIBDescriptor
	res.Magic = binary.LittleEndian.Uint32(b[0:4])
	res.Version = binary.LittleEndian.Uint16(b[4:6])
	res.MaxWidth = binary.LittleEndian.Uint16(b[6:8])
	res.MaxHeight = binary.LittleEndian.Uint16(b[8:10])
	res.PreferredWidth = binary.LittleEndian.Uint16(b[10:12])
	res.PreferredHeight = binary.LittleEndian.Uint16(b[12:14])
	res.SupportedFlags = binary.LittleEndian.Uint16(b[14:16])
	res.MaxPayloadBytes = binary.LittleEndian.Uint32(b[16:20])
	res.ConnectionEpoch = binary.LittleEndian.Uint32(b[20:24])
	copy(res.Reserved[:], b[24:32])
	return res, nil
}

// PNIBSetModeReq represents the 12-byte EP0 PNIB_REQ_SET_MODE payload.
type PNIBSetModeReq struct {
	Width           uint16
	Height          uint16
	RefreshHz       uint16
	FormatFlags     uint16
	ConnectionEpoch uint32
}

// Encode serializes PNIBSetModeReq into a 12-byte little-endian slice.
func (r PNIBSetModeReq) Encode() []byte {
	buf := make([]byte, PNIBSetModeSize)
	binary.LittleEndian.PutUint16(buf[0:2], r.Width)
	binary.LittleEndian.PutUint16(buf[2:4], r.Height)
	binary.LittleEndian.PutUint16(buf[4:6], r.RefreshHz)
	binary.LittleEndian.PutUint16(buf[6:8], r.FormatFlags)
	binary.LittleEndian.PutUint32(buf[8:12], r.ConnectionEpoch)
	return buf
}

// DecodePNIBSetModeReq parses a 12-byte PNIBSetModeReq.
func DecodePNIBSetModeReq(b []byte) (PNIBSetModeReq, error) {
	if len(b) < PNIBSetModeSize {
		return PNIBSetModeReq{}, ErrShortBuffer
	}
	return PNIBSetModeReq{
		Width:           binary.LittleEndian.Uint16(b[0:2]),
		Height:          binary.LittleEndian.Uint16(b[2:4]),
		RefreshHz:       binary.LittleEndian.Uint16(b[4:6]),
		FormatFlags:     binary.LittleEndian.Uint16(b[6:8]),
		ConnectionEpoch: binary.LittleEndian.Uint32(b[8:12]),
	}, nil
}

// PNIBStatus represents the 16-byte EP0 PNIB_REQ_GET_STATUS response.
type PNIBStatus struct {
	ConnectionEpoch  uint32
	LastFrameSeq     uint32
	Width            uint16
	Height           uint16
	BaselineComplete uint8
	StatusCode       uint8
	DesiredTopology  uint8
	ConfigSeq        uint8
}

// Encode serializes PNIBStatus into a 16-byte little-endian slice.
func (s PNIBStatus) Encode() []byte {
	buf := make([]byte, PNIBStatusSize)
	binary.LittleEndian.PutUint32(buf[0:4], s.ConnectionEpoch)
	binary.LittleEndian.PutUint32(buf[4:8], s.LastFrameSeq)
	binary.LittleEndian.PutUint16(buf[8:10], s.Width)
	binary.LittleEndian.PutUint16(buf[10:12], s.Height)
	buf[12] = s.BaselineComplete
	buf[13] = s.StatusCode
	buf[14] = s.DesiredTopology
	buf[15] = s.ConfigSeq
	return buf
}

// DecodePNIBStatus parses a 16-byte PNIBStatus.
func DecodePNIBStatus(b []byte) (PNIBStatus, error) {
	if len(b) < PNIBStatusSize {
		return PNIBStatus{}, ErrShortBuffer
	}
	return PNIBStatus{
		ConnectionEpoch:  binary.LittleEndian.Uint32(b[0:4]),
		LastFrameSeq:     binary.LittleEndian.Uint32(b[4:8]),
		Width:            binary.LittleEndian.Uint16(b[8:10]),
		Height:           binary.LittleEndian.Uint16(b[10:12]),
		BaselineComplete: b[12],
		StatusCode:       b[13],
		DesiredTopology:  b[14],
		ConfigSeq:        b[15],
	}, nil
}

// PNIBDisplayConfig represents the 16-byte EP0 PNIB_REQ_GET_CONFIG (0x74) response.
type PNIBDisplayConfig struct {
	DesiredWidth     uint16
	DesiredHeight    uint16
	DesiredRefreshHz uint16
	StreamMaxWidth   uint16
	StreamMaxHeight  uint16
	DesiredTopology  uint8
	ConfigSeq        uint8
	MaxRefreshHz     uint16
	Reserved         uint16
}

// Encode serializes PNIBDisplayConfig into a 16-byte little-endian slice.
func (c PNIBDisplayConfig) Encode() []byte {
	buf := make([]byte, PNIBDisplayConfigSize)
	binary.LittleEndian.PutUint16(buf[0:2], c.DesiredWidth)
	binary.LittleEndian.PutUint16(buf[2:4], c.DesiredHeight)
	binary.LittleEndian.PutUint16(buf[4:6], c.DesiredRefreshHz)
	binary.LittleEndian.PutUint16(buf[6:8], c.StreamMaxWidth)
	binary.LittleEndian.PutUint16(buf[8:10], c.StreamMaxHeight)
	buf[10] = c.DesiredTopology
	buf[11] = c.ConfigSeq
	binary.LittleEndian.PutUint16(buf[12:14], c.MaxRefreshHz)
	binary.LittleEndian.PutUint16(buf[14:16], c.Reserved)
	return buf
}

// DecodePNIBDisplayConfig parses a 16-byte PNIBDisplayConfig.
func DecodePNIBDisplayConfig(b []byte) (PNIBDisplayConfig, error) {
	if len(b) < PNIBDisplayConfigSize {
		return PNIBDisplayConfig{}, ErrShortBuffer
	}
	return PNIBDisplayConfig{
		DesiredWidth:     binary.LittleEndian.Uint16(b[0:2]),
		DesiredHeight:    binary.LittleEndian.Uint16(b[2:4]),
		DesiredRefreshHz: binary.LittleEndian.Uint16(b[4:6]),
		StreamMaxWidth:   binary.LittleEndian.Uint16(b[6:8]),
		StreamMaxHeight:  binary.LittleEndian.Uint16(b[8:10]),
		DesiredTopology:  b[10],
		ConfigSeq:        b[11],
		MaxRefreshHz:     binary.LittleEndian.Uint16(b[12:14]),
		Reserved:         binary.LittleEndian.Uint16(b[14:16]),
	}, nil
}

// PNIBTopologyName maps a PNIBTopology* code to its string identifier.
func PNIBTopologyName(code uint8) string {
	switch code {
	case PNIBTopologyClone:
		return "clone"
	case PNIBTopologyExtend:
		return "extend"
	case PNIBTopologyInternal:
		return "internal"
	default:
		return "unchanged"
	}
}

// ParsePNIBTopology parses a topology name into a PNIBTopology* code.
func ParsePNIBTopology(name string) (uint8, error) {
	switch name {
	case "unchanged":
		return PNIBTopologyUnchanged, nil
	case "clone":
		return PNIBTopologyClone, nil
	case "extend":
		return PNIBTopologyExtend, nil
	case "internal":
		return PNIBTopologyInternal, nil
	default:
		return 0, fmt.Errorf("%w: unsupported topology %q", ErrInvalidPayload, name)
	}
}

// SetPNIBMode applies a PNIB_REQ_SET_MODE control request, resetting
// BaselineComplete, advancing ConnectionEpoch monotonically, and marking the
// active protocol as idd-bulk.
func (fb *Framebuffer) SetPNIBMode(width, height int, formatFlags uint16, reqEpoch uint64) error {
	if width <= 0 || height <= 0 || width > MaxFrameWidth || height > MaxFrameHeight {
		return fmt.Errorf("%w: %dx%d", ErrOutOfBounds, width, height)
	}
	var fmtCode PixelFormat
	switch formatFlags {
	case PNIBFlagRGB565, PNIBFlagJPEG:
		fmtCode = GUD_PIXEL_FORMAT_RGB565
	case PNIBFlagXRGB8888:
		fmtCode = GUD_PIXEL_FORMAT_XRGB8888
	default:
		return fmt.Errorf("%w: unsupported PNIB format flags 0x%04x", ErrUnsupportedFormat, formatFlags)
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()

	if fb.width != width || fb.height != height {
		fb.width = width
		fb.height = height
		fb.rgba = image.NewRGBA(image.Rect(0, 0, width, height))
	}
	fb.pixelFormat = fmtCode
	fb.protocol = string(ProtocolIDDBulk)
	if reqEpoch > 0 && reqEpoch >= fb.connectionEpoch {
		fb.connectionEpoch = reqEpoch
		fb.invalidateBaselineLocked(false)
	} else {
		fb.invalidateBaselineLocked(true)
	}
	return nil
}

// ResyncWithEpoch handles PNIB_REQ_RESYNC, resetting BaselineComplete, clearing
// cached frames, and aligning or advancing ConnectionEpoch monotonically.
func (fb *Framebuffer) ResyncWithEpoch(reqEpoch uint64) uint64 {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.protocol = string(ProtocolIDDBulk)
	if reqEpoch > 0 && reqEpoch >= fb.connectionEpoch {
		fb.connectionEpoch = reqEpoch
		fb.invalidateBaselineLocked(false)
	} else {
		fb.invalidateBaselineLocked(true)
	}
	return fb.connectionEpoch
}

// parseJPEGDimensions inspects SOI + SOF headers without decoding pixel data.
func parseJPEGDimensions(b []byte) (int, int, error) {
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return 0, 0, fmt.Errorf("%w: invalid JPEG SOI", ErrInvalidPayload)
	}
	pos := 2
	for pos < len(b) {
		for pos < len(b) && b[pos] != 0xFF {
			pos++
		}
		for pos < len(b) && b[pos] == 0xFF {
			pos++
		}
		if pos >= len(b) {
			break
		}
		marker := b[pos]
		pos++
		if marker == 0x00 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD9) {
			continue
		}
		if marker == 0xDA || pos+2 > len(b) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(b[pos : pos+2]))
		if segLen < 2 || pos+segLen > len(b) {
			return 0, 0, fmt.Errorf("%w: truncated JPEG segment 0x%02x", ErrInvalidPayload, marker)
		}
		if marker == 0xC0 || marker == 0xC1 || marker == 0xC2 || marker == 0xC3 {
			if segLen < 7 {
				return 0, 0, fmt.Errorf("%w: truncated JPEG SOF", ErrInvalidPayload)
			}
			h := int(binary.BigEndian.Uint16(b[pos+3 : pos+5]))
			w := int(binary.BigEndian.Uint16(b[pos+5 : pos+7]))
			if w <= 0 || h <= 0 {
				return 0, 0, fmt.Errorf("%w: invalid JPEG dimensions %dx%d", ErrInvalidPayload, w, h)
			}
			return w, h, nil
		}
		pos += segLen
	}
	return 0, 0, fmt.Errorf("%w: JPEG SOF marker not found", ErrInvalidPayload)
}

// ApplyPNIBFrame validates and ingests a PNIB bulk OUT frame into Framebuffer.
func (fb *Framebuffer) ApplyPNIBFrame(hdr PNIBFrameHeader, payload []byte) error {
	if err := hdr.Validate(); err != nil {
		return err
	}
	if uint64(len(payload)) != uint64(hdr.PayloadLen) {
		return fmt.Errorf("%w: payload length %d != header payload_len %d",
			ErrInvalidPayload, len(payload), hdr.PayloadLen)
	}

	isFullBaseline := hdr.Flags&PNIBFlagFullBaseline != 0 &&
		hdr.X == 0 && hdr.Y == 0 && hdr.W == hdr.DisplayW && hdr.H == hdr.DisplayH
	isJPEG := hdr.Flags&PNIBFlagJPEG != 0
	isLZ4 := hdr.Flags&PNIBFlagLZ4 != 0

	var fmtCode PixelFormat
	var bpp int
	if !isJPEG {
		if hdr.Flags&PNIBFlagXRGB8888 != 0 {
			fmtCode = GUD_PIXEL_FORMAT_XRGB8888
			bpp = 4
		} else {
			fmtCode = GUD_PIXEL_FORMAT_RGB565
			bpp = 2
		}
	}

	// Zero-decode fast path for full-baseline JPEG; dirty rects decode lazily.
	var decodedImg image.Image
	if isJPEG {
		if isFullBaseline {
			jw, jh, err := parseJPEGDimensions(payload)
			if err != nil {
				return err
			}
			if jw != int(hdr.W) || jh != int(hdr.H) {
				return fmt.Errorf("%w: jpeg bounds %dx%d != rect %dx%d",
					ErrInvalidPayload, jw, jh, hdr.W, hdr.H)
			}
		} else {
			img, err := jpeg.Decode(bytes.NewReader(payload))
			if err != nil {
				return fmt.Errorf("%w: jpeg decode: %v", ErrInvalidPayload, err)
			}
			b := img.Bounds()
			if b.Dx() != int(hdr.W) || b.Dy() != int(hdr.H) {
				return fmt.Errorf("%w: jpeg bounds %dx%d != rect %dx%d",
					ErrInvalidPayload, b.Dx(), b.Dy(), hdr.W, hdr.H)
			}
			decodedImg = img
		}
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()

	if fb.connectionEpoch > 0 {
		if hdr.ConnectionEpoch == 0 || uint64(hdr.ConnectionEpoch) < fb.connectionEpoch {
			return fmt.Errorf("%w: frame epoch %d < active epoch %d",
				ErrPNIBStaleEpoch, hdr.ConnectionEpoch, fb.connectionEpoch)
		}
		if uint64(hdr.ConnectionEpoch) > fb.connectionEpoch {
			fb.connectionEpoch = uint64(hdr.ConnectionEpoch)
			if !isFullBaseline {
				fb.invalidateBaselineLocked(false)
			}
		}
	} else if hdr.ConnectionEpoch > 0 {
		fb.connectionEpoch = uint64(hdr.ConnectionEpoch)
	}

	if !isFullBaseline {
		if !fb.baselineComplete {
			return ErrBaselineIncomplete
		}
		if int(hdr.DisplayW) != fb.width || int(hdr.DisplayH) != fb.height {
			return fmt.Errorf("%w: dirty frame display %dx%d != active %dx%d",
				ErrOutOfBounds, hdr.DisplayW, hdr.DisplayH, fb.width, fb.height)
		}
	} else if int(hdr.DisplayW) != fb.width || int(hdr.DisplayH) != fb.height {
		fb.width = int(hdr.DisplayW)
		fb.height = int(hdr.DisplayH)
		fb.rgba = image.NewRGBA(image.Rect(0, 0, fb.width, fb.height))
		fb.jpegCache = nil
		fb.dirty = false
		fb.clearOpaqueBlackLocked()
	}

	fb.protocol = string(ProtocolIDDBulk)
	now := time.Now()

	if isJPEG {
		fb.frames++
		fb.frameSeq = uint64(hdr.FrameSeq)
		fb.lastFrameTS = float64(now.UnixNano()) / 1e9

		if isFullBaseline {
			fb.baselineComplete = true
			if cap(fb.jpegCache) < len(payload) {
				fb.jpegCache = make([]byte, len(payload))
			} else {
				fb.jpegCache = fb.jpegCache[:len(payload)]
			}
			copy(fb.jpegCache, payload)
			fb.jpegWidth = fb.width
			fb.jpegHeight = fb.height
			fb.jpegTS = fb.lastFrameTS
			fb.lastEncode = now
			fb.dirty = false
			fb.rgbaStale = true
			return nil
		}

		if fb.rgbaStale && len(fb.jpegCache) > 0 {
			if baseImg, err := jpeg.Decode(bytes.NewReader(fb.jpegCache)); err == nil {
				draw.Draw(fb.rgba, fb.rgba.Bounds(), baseImg, baseImg.Bounds().Min, draw.Src)
			}
			fb.rgbaStale = false
		}
		dstRect := image.Rect(int(hdr.X), int(hdr.Y), int(hdr.X)+int(hdr.W), int(hdr.Y)+int(hdr.H))
		draw.Draw(fb.rgba, dstRect, decodedImg, decodedImg.Bounds().Min, draw.Src)

		fb.dirty = true
		if len(fb.jpegCache) == 0 || now.Sub(fb.lastEncode) >= fb.encodeEvery {
			if err := fb.encodeJPEGLocked(now); err != nil {
				return err
			}
		}
		return nil
	}

	rawLen := uint64(hdr.W) * uint64(hdr.H) * uint64(bpp)
	if rawLen == 0 || rawLen > MaxBufferBytes {
		return fmt.Errorf("%w: pixel buffer too large (%d bytes)", ErrInvalidPayload, rawLen)
	}

	var pixels []byte
	if isLZ4 {
		if cap(fb.decompBuf) < int(rawLen) {
			fb.decompBuf = make([]byte, int(rawLen))
		} else {
			fb.decompBuf = fb.decompBuf[:int(rawLen)]
		}
		n, err := DecompressLZ4Block(payload, fb.decompBuf)
		if err != nil {
			return err
		}
		if n != int(rawLen) {
			return fmt.Errorf("%w: lz4 decompressed %d bytes, expected %d", ErrInvalidPayload, n, rawLen)
		}
		pixels = fb.decompBuf
	} else {
		if uint64(len(payload)) != rawLen {
			return fmt.Errorf("%w: raw payload length %d != expected %d", ErrInvalidPayload, len(payload), rawLen)
		}
		pixels = payload
	}

	fb.pixelFormat = fmtCode
	fb.rgbaStale = false
	fb.blitRectLocked(int(hdr.X), int(hdr.Y), int(hdr.W), int(hdr.H), pixels)

	fb.frames++
	fb.frameSeq = uint64(hdr.FrameSeq)
	fb.lastFrameTS = float64(now.UnixNano()) / 1e9
	if isFullBaseline {
		fb.baselineComplete = true
	}
	fb.dirty = true

	if fb.baselineComplete && len(fb.jpegCache) == 0 {
		if err := fb.encodeJPEGLocked(now); err != nil {
			return err
		}
	}
	return nil
}

// ReadPNIBFrame reads and validates one PNIB frame header followed by payload_len
// bytes from r, reusing scratch capacity when possible.
func ReadPNIBFrame(r io.Reader, scratch []byte) (PNIBFrameHeader, []byte, error) {
	var hdrBuf [PNIBHeaderSize]byte
	if _, err := io.ReadFull(r, hdrBuf[:]); err != nil {
		return PNIBFrameHeader{}, scratch, err
	}
	hdr, err := DecodePNIBFrameHeader(hdrBuf[:])
	if err != nil {
		return PNIBFrameHeader{}, scratch, err
	}
	if err := hdr.Validate(); err != nil {
		return PNIBFrameHeader{}, scratch, err
	}

	n := int(hdr.PayloadLen)
	if cap(scratch) < n {
		scratch = make([]byte, n)
	} else {
		scratch = scratch[:n]
	}
	if _, err := io.ReadFull(r, scratch); err != nil {
		return PNIBFrameHeader{}, scratch, err
	}
	return hdr, scratch, nil
}

// RunPNIBBulkStream reads PNIB frames from r until EOF, ctx cancellation, or
// a framing/stream error, applying valid frames to fb.
func RunPNIBBulkStream(ctx context.Context, r io.Reader, fb *Framebuffer) error {
	var scratch []byte
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		hdr, buf, err := ReadPNIBFrame(r, scratch)
		scratch = buf
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		_ = fb.ApplyPNIBFrame(hdr, scratch)
	}
}
