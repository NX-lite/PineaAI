package windisplay

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
)

const (
	PNVDMagic        = "PNVD"
	PNVDVersion      = uint8(1)
	PNVDCodecJPEG    = uint8(1)
	PNVDFlagVirtual  = uint16(0x01)
	PNVDHeaderSize   = 20
	PNVDMaxPayload   = 4 * 1024 * 1024 // 4194304 bytes
	PNVDMaxDimension = 4096
)

// ViewportPayload represents the JSON body for POST /api/v1/hid/viewport.
type ViewportPayload struct {
	X           float64
	Y           float64
	W           float64
	H           float64
	MonitorName string
	Reset       bool
}

// NewViewportSetPayload constructs a normalized viewport payload.
func NewViewportSetPayload(x, y, w, h float64, monitorName string) ViewportPayload {
	return ViewportPayload{
		X:           x,
		Y:           y,
		W:           w,
		H:           h,
		MonitorName: monitorName,
	}
}

// NewViewportResetPayload constructs a viewport reset payload.
func NewViewportResetPayload() ViewportPayload {
	return ViewportPayload{Reset: true}
}

// MarshalJSON encodes either {"reset":true} or the normalized viewport coordinates.
func (p ViewportPayload) MarshalJSON() ([]byte, error) {
	if p.Reset {
		return json.Marshal(struct {
			Reset bool `json:"reset"`
		}{
			Reset: true,
		})
	}
	return json.Marshal(struct {
		X           float64 `json:"x"`
		Y           float64 `json:"y"`
		W           float64 `json:"w"`
		H           float64 `json:"h"`
		MonitorName string  `json:"monitor_name"`
	}{
		X:           p.X,
		Y:           p.Y,
		W:           p.W,
		H:           p.H,
		MonitorName: p.MonitorName,
	})
}

// EncodeViewportJSON encodes a ViewportPayload as JSON bytes.
func EncodeViewportJSON(p ViewportPayload) ([]byte, error) {
	return json.Marshal(p)
}

// ModePayload represents the JSON body for POST /api/v1/mode.
type ModePayload struct {
	VideoSource string `json:"video_source"`
}

// EncodePNVDHeader packs a 20-byte big-endian PNVD frame header.
func EncodePNVDHeader(codec uint8, flags uint16, width, height uint16, seq uint32, payloadLen uint32) ([PNVDHeaderSize]byte, error) {
	var hdr [PNVDHeaderSize]byte

	if codec == 0 {
		return hdr, errors.New("pnvd: codec must be non-zero")
	}
	if width == 0 || height == 0 || width > PNVDMaxDimension || height > PNVDMaxDimension {
		return hdr, fmt.Errorf("pnvd: invalid frame dimensions %dx%d", width, height)
	}
	if payloadLen == 0 || payloadLen > PNVDMaxPayload {
		return hdr, fmt.Errorf("pnvd: payload length %d outside valid range 1..%d", payloadLen, PNVDMaxPayload)
	}

	copy(hdr[0:4], PNVDMagic)
	hdr[4] = PNVDVersion
	hdr[5] = codec
	binary.BigEndian.PutUint16(hdr[6:8], flags)
	binary.BigEndian.PutUint16(hdr[8:10], width)
	binary.BigEndian.PutUint16(hdr[10:12], height)
	binary.BigEndian.PutUint32(hdr[12:16], seq)
	binary.BigEndian.PutUint32(hdr[16:20], payloadLen)

	return hdr, nil
}

// EncodePNVDFrame packs a 20-byte PNVD header followed by the JPEG payload.
func EncodePNVDFrame(jpegBytes []byte, width, height uint16, seq uint32, virtual bool) ([]byte, error) {
	if len(jpegBytes) == 0 || len(jpegBytes) > PNVDMaxPayload {
		return nil, fmt.Errorf("pnvd: payload length %d outside valid range 1..%d", len(jpegBytes), PNVDMaxPayload)
	}

	var flags uint16
	if virtual {
		flags = PNVDFlagVirtual
	}

	hdr, err := EncodePNVDHeader(PNVDCodecJPEG, flags, width, height, seq, uint32(len(jpegBytes)))
	if err != nil {
		return nil, err
	}

	frame := make([]byte, PNVDHeaderSize+len(jpegBytes))
	copy(frame[:PNVDHeaderSize], hdr[:])
	copy(frame[PNVDHeaderSize:], jpegBytes)
	return frame, nil
}
