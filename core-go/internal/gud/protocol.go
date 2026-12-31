package gud

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// Protocol selects the USB display wire protocol served over FunctionFS.
type Protocol string

const (
	ProtocolAuto    Protocol = "auto"
	ProtocolGUD     Protocol = "gud"
	ProtocolIDDBulk Protocol = "idd-bulk"
)

// ParseProtocol validates a --protocol flag value.
func ParseProtocol(raw string) (Protocol, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ProtocolAuto):
		return ProtocolAuto, nil
	case string(ProtocolGUD):
		return ProtocolGUD, nil
	case string(ProtocolIDDBulk):
		return ProtocolIDDBulk, nil
	default:
		return "", fmt.Errorf("gud: unsupported protocol %q (expected auto, gud, or idd-bulk)", raw)
	}
}

// GUD USB control request codes from include/drm/gud.h.
const (
	GUD_REQ_GET_STATUS                    uint8 = 0x00
	GUD_REQ_GET_DESCRIPTOR                uint8 = 0x01
	GUD_REQ_GET_FORMATS                   uint8 = 0x40
	GUD_REQ_GET_PROPERTIES                uint8 = 0x41
	GUD_REQ_GET_CONNECTORS                uint8 = 0x50
	GUD_REQ_GET_CONNECTOR_PROPERTIES      uint8 = 0x51
	GUD_REQ_GET_CONNECTOR_TV_MODE_VALUES  uint8 = 0x52
	GUD_REQ_SET_CONNECTOR_FORCE_DETECT    uint8 = 0x53
	GUD_REQ_GET_CONNECTOR_STATUS          uint8 = 0x54
	GUD_REQ_GET_CONNECTOR_MODES           uint8 = 0x55
	GUD_REQ_GET_CONNECTOR_EDID            uint8 = 0x56
	GUD_REQ_SET_BUFFER                    uint8 = 0x60
	GUD_REQ_SET_STATE_CHECK               uint8 = 0x61
	GUD_REQ_SET_STATE_COMMIT              uint8 = 0x62
	GUD_REQ_SET_CONTROLLER_ENABLE         uint8 = 0x63
	GUD_REQ_SET_DISPLAY_ENABLE            uint8 = 0x64
)

// GUD protocol constants and flags from include/drm/gud.h.
const (
	GUD_DISPLAY_MAGIC   uint32 = 0x1d50614d
	GUD_PROTOCOL_VER    uint8  = 1
	GUD_COMPRESSION_LZ4 uint8  = 0x01

	GUD_DISPLAY_FLAG_STATUS_ON_SET uint32 = 1 << 0
	GUD_DISPLAY_FLAG_FULL_UPDATE   uint32 = 1 << 1

	GUD_STATUS_OK                    uint8 = 0x00
	GUD_STATUS_BUSY                  uint8 = 0x01
	GUD_STATUS_REQUEST_NOT_SUPPORTED uint8 = 0x02
	GUD_STATUS_PROTOCOL_ERROR        uint8 = 0x03
	GUD_STATUS_INVALID_PARAMETER     uint8 = 0x04
	GUD_STATUS_ERROR                 uint8 = 0x05

	GUD_CONNECTOR_STATUS_DISCONNECTED uint8 = 0x00
	GUD_CONNECTOR_STATUS_CONNECTED    uint8 = 0x01
	GUD_CONNECTOR_STATUS_UNKNOWN      uint8 = 0x02
	GUD_CONNECTOR_STATUS_CHANGED      uint8 = 1 << 7

	GUD_CONNECTOR_TYPE_PANEL       uint8 = 0
	GUD_CONNECTOR_TYPE_VGA         uint8 = 1
	GUD_CONNECTOR_TYPE_DVID        uint8 = 2
	GUD_CONNECTOR_TYPE_DVII        uint8 = 3
	GUD_CONNECTOR_TYPE_DVIA        uint8 = 4
	GUD_CONNECTOR_TYPE_COMPOSITE   uint8 = 5
	GUD_CONNECTOR_TYPE_SVIDEO      uint8 = 6
	GUD_CONNECTOR_TYPE_LVDS        uint8 = 7
	GUD_CONNECTOR_TYPE_COMPONENT   uint8 = 8
	GUD_CONNECTOR_TYPE_9PIN_DIN    uint8 = 9
	GUD_CONNECTOR_TYPE_DISPLAYPORT uint8 = 10
	GUD_CONNECTOR_TYPE_HDMIA       uint8 = 11
	GUD_CONNECTOR_TYPE_HDMIB       uint8 = 12
	GUD_CONNECTOR_TYPE_TV          uint8 = 13
	GUD_CONNECTOR_TYPE_EDP         uint8 = 14
	GUD_CONNECTOR_TYPE_VIRTUAL     uint8 = 15
	GUD_CONNECTOR_TYPE_DSI         uint8 = 16
	GUD_CONNECTOR_TYPE_DPI         uint8 = 17

	GUD_CONNECTOR_FLAGS_POLL_STATUS uint32 = 1 << 0
	GUD_CONNECTOR_FLAGS_INTERLACE   uint32 = 1 << 1
	GUD_CONNECTOR_FLAGS_DOUBLESCAN  uint32 = 1 << 2

	GUD_DISPLAY_MODE_FLAG_PHSYNC uint32 = 1 << 0
	GUD_DISPLAY_MODE_FLAG_NHSYNC uint32 = 1 << 1
	GUD_DISPLAY_MODE_FLAG_PVSYNC uint32 = 1 << 2
	GUD_DISPLAY_MODE_FLAG_NVSYNC uint32 = 1 << 3
)

// PixelFormat identifies a GUD pixel format wire code.
type PixelFormat uint8

const (
	GUD_PIXEL_FORMAT_R1       PixelFormat = 0x01
	GUD_PIXEL_FORMAT_R8       PixelFormat = 0x08
	GUD_PIXEL_FORMAT_XRGB1111 PixelFormat = 0x20
	GUD_PIXEL_FORMAT_RGB332   PixelFormat = 0x30
	GUD_PIXEL_FORMAT_RGB565   PixelFormat = 0x40
	GUD_PIXEL_FORMAT_RGB888   PixelFormat = 0x50
	GUD_PIXEL_FORMAT_XRGB8888 PixelFormat = 0x80
	GUD_PIXEL_FORMAT_ARGB8888 PixelFormat = 0x81
)

// String returns the canonical name of supported pixel formats.
func (f PixelFormat) String() string {
	switch f {
	case GUD_PIXEL_FORMAT_RGB565:
		return "RGB565"
	case GUD_PIXEL_FORMAT_RGB888:
		return "RGB888"
	case GUD_PIXEL_FORMAT_XRGB8888:
		return "XRGB8888"
	case GUD_PIXEL_FORMAT_ARGB8888:
		return "ARGB8888"
	default:
		return fmt.Sprintf("0x%02x", uint8(f))
	}
}

// BytesPerPixel returns the bytes per pixel for supported formats.
func (f PixelFormat) BytesPerPixel() (int, bool) {
	switch f {
	case GUD_PIXEL_FORMAT_RGB565:
		return 2, true
	case GUD_PIXEL_FORMAT_RGB888:
		return 3, true
	case GUD_PIXEL_FORMAT_XRGB8888:
		return 4, true
	default:
		return 0, false
	}
}

// Wire struct sizes from include/drm/gud.h.
const (
	DisplayDescriptorSize   = 30
	ConnectorDescriptorSize = 5
	DisplayModeSize         = 24
	PropertySize            = 10
	SetBufferReqSize        = 25
	StateReqMinSize         = DisplayModeSize + 2
	EDIDSize                = 128
)

var (
	ErrShortBuffer   = errors.New("gud: buffer too short")
	ErrInvalidHeader = errors.New("gud: invalid wire payload")
)

// DisplayDescriptor represents struct gud_display_descriptor_req (30 bytes).
type DisplayDescriptor struct {
	Magic         uint32
	Version       uint8
	Flags         uint32
	Compression   uint8
	MaxBufferSize uint32
	MinWidth      uint32
	MaxWidth      uint32
	MinHeight     uint32
	MaxHeight     uint32
}

// Encode serializes DisplayDescriptor in little-endian wire order.
func (d DisplayDescriptor) Encode() []byte {
	buf := make([]byte, DisplayDescriptorSize)
	binary.LittleEndian.PutUint32(buf[0:4], d.Magic)
	buf[4] = d.Version
	binary.LittleEndian.PutUint32(buf[5:9], d.Flags)
	buf[9] = d.Compression
	binary.LittleEndian.PutUint32(buf[10:14], d.MaxBufferSize)
	binary.LittleEndian.PutUint32(buf[14:18], d.MinWidth)
	binary.LittleEndian.PutUint32(buf[18:22], d.MaxWidth)
	binary.LittleEndian.PutUint32(buf[22:26], d.MinHeight)
	binary.LittleEndian.PutUint32(buf[26:30], d.MaxHeight)
	return buf
}

// DecodeDisplayDescriptor parses a 30-byte gud_display_descriptor_req.
func DecodeDisplayDescriptor(b []byte) (DisplayDescriptor, error) {
	if len(b) < DisplayDescriptorSize {
		return DisplayDescriptor{}, ErrShortBuffer
	}
	return DisplayDescriptor{
		Magic:         binary.LittleEndian.Uint32(b[0:4]),
		Version:       b[4],
		Flags:         binary.LittleEndian.Uint32(b[5:9]),
		Compression:   b[9],
		MaxBufferSize: binary.LittleEndian.Uint32(b[10:14]),
		MinWidth:      binary.LittleEndian.Uint32(b[14:18]),
		MaxWidth:      binary.LittleEndian.Uint32(b[18:22]),
		MinHeight:     binary.LittleEndian.Uint32(b[22:26]),
		MaxHeight:     binary.LittleEndian.Uint32(b[26:30]),
	}, nil
}

// ConnectorDescriptor represents struct gud_connector_descriptor_req (5 bytes).
type ConnectorDescriptor struct {
	ConnectorType uint8
	Flags         uint32
}

// Encode serializes ConnectorDescriptor in little-endian wire order.
func (c ConnectorDescriptor) Encode() []byte {
	buf := make([]byte, ConnectorDescriptorSize)
	buf[0] = c.ConnectorType
	binary.LittleEndian.PutUint32(buf[1:5], c.Flags)
	return buf
}

// DecodeConnectorDescriptor parses a 5-byte gud_connector_descriptor_req.
func DecodeConnectorDescriptor(b []byte) (ConnectorDescriptor, error) {
	if len(b) < ConnectorDescriptorSize {
		return ConnectorDescriptor{}, ErrShortBuffer
	}
	return ConnectorDescriptor{
		ConnectorType: b[0],
		Flags:         binary.LittleEndian.Uint32(b[1:5]),
	}, nil
}

// Property represents struct gud_property_req (10 bytes).
type Property struct {
	Prop uint16
	Val  uint64
}

// Encode serializes Property in little-endian wire order.
func (p Property) Encode() []byte {
	buf := make([]byte, PropertySize)
	binary.LittleEndian.PutUint16(buf[0:2], p.Prop)
	binary.LittleEndian.PutUint64(buf[2:10], p.Val)
	return buf
}

// DecodeProperty parses a 10-byte gud_property_req.
func DecodeProperty(b []byte) (Property, error) {
	if len(b) < PropertySize {
		return Property{}, ErrShortBuffer
	}
	return Property{
		Prop: binary.LittleEndian.Uint16(b[0:2]),
		Val:  binary.LittleEndian.Uint64(b[2:10]),
	}, nil
}

// DisplayMode represents struct gud_display_mode_req (24 bytes).
type DisplayMode struct {
	Clock      uint32
	HDisplay   uint16
	HSyncStart uint16
	HSyncEnd   uint16
	HTotal     uint16
	VDisplay   uint16
	VSyncStart uint16
	VSyncEnd   uint16
	VTotal     uint16
	Flags      uint32
}

// Encode writes DisplayMode into a 24-byte slice in little-endian wire order.
func (m DisplayMode) Encode() []byte {
	buf := make([]byte, DisplayModeSize)
	m.EncodeTo(buf)
	return buf
}

// EncodeTo writes DisplayMode into dst[0:24].
func (m DisplayMode) EncodeTo(dst []byte) {
	binary.LittleEndian.PutUint32(dst[0:4], m.Clock)
	binary.LittleEndian.PutUint16(dst[4:6], m.HDisplay)
	binary.LittleEndian.PutUint16(dst[6:8], m.HSyncStart)
	binary.LittleEndian.PutUint16(dst[8:10], m.HSyncEnd)
	binary.LittleEndian.PutUint16(dst[10:12], m.HTotal)
	binary.LittleEndian.PutUint16(dst[12:14], m.VDisplay)
	binary.LittleEndian.PutUint16(dst[14:16], m.VSyncStart)
	binary.LittleEndian.PutUint16(dst[16:18], m.VSyncEnd)
	binary.LittleEndian.PutUint16(dst[18:20], m.VTotal)
	binary.LittleEndian.PutUint32(dst[20:24], m.Flags)
}

// DecodeDisplayMode parses a 24-byte gud_display_mode_req.
func DecodeDisplayMode(b []byte) (DisplayMode, error) {
	if len(b) < DisplayModeSize {
		return DisplayMode{}, ErrShortBuffer
	}
	return DisplayMode{
		Clock:      binary.LittleEndian.Uint32(b[0:4]),
		HDisplay:   binary.LittleEndian.Uint16(b[4:6]),
		HSyncStart: binary.LittleEndian.Uint16(b[6:8]),
		HSyncEnd:   binary.LittleEndian.Uint16(b[8:10]),
		HTotal:     binary.LittleEndian.Uint16(b[10:12]),
		VDisplay:   binary.LittleEndian.Uint16(b[12:14]),
		VSyncStart: binary.LittleEndian.Uint16(b[14:16]),
		VSyncEnd:   binary.LittleEndian.Uint16(b[16:18]),
		VTotal:     binary.LittleEndian.Uint16(b[18:20]),
		Flags:      binary.LittleEndian.Uint32(b[20:24]),
	}, nil
}

// EncodeDisplayModes encodes a slice of DisplayModes sequentially.
func EncodeDisplayModes(modes []DisplayMode) []byte {
	buf := make([]byte, len(modes)*DisplayModeSize)
	for i, m := range modes {
		m.EncodeTo(buf[i*DisplayModeSize : (i+1)*DisplayModeSize])
	}
	return buf
}

// StandardDisplayModes returns the supported display modes:
// 1280x720@60, 1920x1080@30, and 1024x768@60.
// If preferredWidth and preferredHeight match one of them, it is placed first.
func StandardDisplayModes(preferredWidth, preferredHeight int) []DisplayMode {
	modes := []DisplayMode{
		{
			Clock:      74250,
			HDisplay:   1280,
			HSyncStart: 1390,
			HSyncEnd:   1430,
			HTotal:     1650,
			VDisplay:   720,
			VSyncStart: 725,
			VSyncEnd:   730,
			VTotal:     750,
			Flags:      GUD_DISPLAY_MODE_FLAG_PHSYNC | GUD_DISPLAY_MODE_FLAG_PVSYNC,
		},
		{
			Clock:      74250,
			HDisplay:   1920,
			HSyncStart: 2008,
			HSyncEnd:   2052,
			HTotal:     2200,
			VDisplay:   1080,
			VSyncStart: 1084,
			VSyncEnd:   1089,
			VTotal:     1125,
			Flags:      GUD_DISPLAY_MODE_FLAG_PHSYNC | GUD_DISPLAY_MODE_FLAG_PVSYNC,
		},
		{
			Clock:      65000,
			HDisplay:   1024,
			HSyncStart: 1048,
			HSyncEnd:   1184,
			HTotal:     1344,
			VDisplay:   768,
			VSyncStart: 771,
			VSyncEnd:   777,
			VTotal:     806,
			Flags:      GUD_DISPLAY_MODE_FLAG_NHSYNC | GUD_DISPLAY_MODE_FLAG_NVSYNC,
		},
	}

	for i, m := range modes {
		if int(m.HDisplay) == preferredWidth && int(m.VDisplay) == preferredHeight {
			if i > 0 {
				modes[0], modes[i] = modes[i], modes[0]
			}
			break
		}
	}
	return modes
}

// SetBufferReq represents struct gud_set_buffer_req (25 bytes).
type SetBufferReq struct {
	X                uint32
	Y                uint32
	Width            uint32
	Height           uint32
	Length           uint32
	Compression      uint8
	CompressedLength uint32
}

// Encode serializes SetBufferReq in little-endian wire order.
func (r SetBufferReq) Encode() []byte {
	buf := make([]byte, SetBufferReqSize)
	binary.LittleEndian.PutUint32(buf[0:4], r.X)
	binary.LittleEndian.PutUint32(buf[4:8], r.Y)
	binary.LittleEndian.PutUint32(buf[8:12], r.Width)
	binary.LittleEndian.PutUint32(buf[12:16], r.Height)
	binary.LittleEndian.PutUint32(buf[16:20], r.Length)
	buf[20] = r.Compression
	binary.LittleEndian.PutUint32(buf[21:25], r.CompressedLength)
	return buf
}

// DecodeSetBufferReq parses a 25-byte gud_set_buffer_req.
func DecodeSetBufferReq(b []byte) (SetBufferReq, error) {
	if len(b) < SetBufferReqSize {
		return SetBufferReq{}, ErrShortBuffer
	}
	return SetBufferReq{
		X:                binary.LittleEndian.Uint32(b[0:4]),
		Y:                binary.LittleEndian.Uint32(b[4:8]),
		Width:            binary.LittleEndian.Uint32(b[8:12]),
		Height:           binary.LittleEndian.Uint32(b[12:16]),
		Length:           binary.LittleEndian.Uint32(b[16:20]),
		Compression:      b[20],
		CompressedLength: binary.LittleEndian.Uint32(b[21:25]),
	}, nil
}

// StateReq represents struct gud_state_req (26+ bytes).
type StateReq struct {
	Mode       DisplayMode
	Format     PixelFormat
	Connector  uint8
	Properties []Property
}

// Encode serializes StateReq in little-endian wire order.
func (s StateReq) Encode() []byte {
	buf := make([]byte, StateReqMinSize+len(s.Properties)*PropertySize)
	s.Mode.EncodeTo(buf[0:DisplayModeSize])
	buf[DisplayModeSize] = uint8(s.Format)
	buf[DisplayModeSize+1] = s.Connector
	for i, p := range s.Properties {
		copy(buf[StateReqMinSize+i*PropertySize:], p.Encode())
	}
	return buf
}

// DecodeStateReq parses a gud_state_req with zero or more trailing properties.
func DecodeStateReq(b []byte) (StateReq, error) {
	if len(b) < StateReqMinSize {
		return StateReq{}, ErrShortBuffer
	}
	rem := len(b) - StateReqMinSize
	if rem%PropertySize != 0 {
		return StateReq{}, ErrInvalidHeader
	}
	mode, err := DecodeDisplayMode(b[0:DisplayModeSize])
	if err != nil {
		return StateReq{}, err
	}
	nProps := rem / PropertySize
	var props []Property
	if nProps > 0 {
		props = make([]Property, nProps)
		for i := 0; i < nProps; i++ {
			off := StateReqMinSize + i*PropertySize
			p, err := DecodeProperty(b[off : off+PropertySize])
			if err != nil {
				return StateReq{}, err
			}
			props[i] = p
		}
	}
	return StateReq{
		Mode:       mode,
		Format:     PixelFormat(b[DisplayModeSize]),
		Connector:  b[DisplayModeSize+1],
		Properties: props,
	}, nil
}

// BuildEDID builds a valid 128-byte VESA EDID v1.3 block with preferred timing
// for preferredWidth x preferredHeight and checksum byte at index 127.
func BuildEDID(preferredWidth, preferredHeight int) []byte {
	edid := make([]byte, EDIDSize)

	// Header (0..7)
	copy(edid[0:8], []byte{0x00, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x00})

	// Manufacturer ID "PNA" (5-bit ASCII: P=16, N=14, A=1 -> 0x41C1, big-endian)
	edid[8] = 0x41
	edid[9] = 0xC1
	// Product code (LE)
	binary.LittleEndian.PutUint16(edid[10:12], 0x0001)
	// Serial number (LE)
	binary.LittleEndian.PutUint32(edid[12:16], 1)
	// Week / Year (1990 + 36 = 2026)
	edid[16] = 1
	edid[17] = 36
	// EDID version 1.3
	edid[18] = 1
	edid[19] = 3

	// Basic display parameters
	edid[20] = 0x80 // Digital input
	edid[21] = 53   // 53 cm horizontal
	edid[22] = 30   // 30 cm vertical
	edid[23] = 120  // Gamma 2.20
	edid[24] = 0x0A // RGB color, preferred timing mode included

	// Standard sRGB chromaticity coordinates (25..34)
	copy(edid[25:35], []byte{0xEE, 0x91, 0xA3, 0x54, 0x4C, 0x99, 0x26, 0x0F, 0x50, 0x54})

	// Established timings: 640x480@60, 800x600@60, 1024x768@60
	edid[35] = 0x21
	edid[36] = 0x08
	edid[37] = 0x00

	// Standard timings (38..53): unused entries marked 0x01, 0x01
	for i := 38; i < 54; i += 2 {
		edid[i] = 0x01
		edid[i+1] = 0x01
	}

	modes := StandardDisplayModes(preferredWidth, preferredHeight)
	// Descriptor 1 (54..71): Preferred detailed timing
	writeEDIDDetailedTiming(edid[54:72], modes[0])
	// Descriptor 2 (72..89): Secondary detailed timing
	writeEDIDDetailedTiming(edid[72:90], modes[1])

	// Descriptor 3 (90..107): Display Product Name
	copy(edid[90:95], []byte{0x00, 0x00, 0x00, 0xFC, 0x00})
	copy(edid[95:108], []byte("PineaCAM GUD\n"))

	// Descriptor 4 (108..125): Display Range Limits
	copy(edid[108:113], []byte{0x00, 0x00, 0x00, 0xFD, 0x00})
	edid[113] = 24  // Min V-rate (Hz)
	edid[114] = 75  // Max V-rate (Hz)
	edid[115] = 15  // Min H-rate (kHz)
	edid[116] = 85  // Max H-rate (kHz)
	edid[117] = 16  // Max pixel clock (160 MHz)
	edid[118] = 0x00
	for i := 119; i < 126; i++ {
		edid[i] = 0x0A
	}

	// Extension count
	edid[126] = 0

	// Checksum so sum(edid[0..127]) mod 256 == 0
	var sum byte
	for i := 0; i < 127; i++ {
		sum += edid[i]
	}
	edid[127] = byte(256 - int(sum))
	return edid
}

func writeEDIDDetailedTiming(dst []byte, m DisplayMode) {
	// Pixel clock in 10 kHz units
	binary.LittleEndian.PutUint16(dst[0:2], uint16(m.Clock/10))

	hActive := m.HDisplay
	hBlank := m.HTotal - m.HDisplay
	vActive := m.VDisplay
	vBlank := m.VTotal - m.VDisplay
	hSyncOffset := m.HSyncStart - m.HDisplay
	hSyncWidth := m.HSyncEnd - m.HSyncStart
	vSyncOffset := m.VSyncStart - m.VDisplay
	vSyncWidth := m.VSyncEnd - m.VSyncStart

	dst[2] = byte(hActive & 0xFF)
	dst[3] = byte(hBlank & 0xFF)
	dst[4] = byte(((hActive >> 8) & 0x0F) << 4) | byte((hBlank>>8)&0x0F)

	dst[5] = byte(vActive & 0xFF)
	dst[6] = byte(vBlank & 0xFF)
	dst[7] = byte(((vActive >> 8) & 0x0F) << 4) | byte((vBlank>>8)&0x0F)

	dst[8] = byte(hSyncOffset & 0xFF)
	dst[9] = byte(hSyncWidth & 0xFF)
	dst[10] = byte(((vSyncOffset & 0x0F) << 4) | (vSyncWidth & 0x0F))
	dst[11] = byte(((hSyncOffset>>8)&0x03)<<6) |
		byte(((hSyncWidth>>8)&0x03)<<4) |
		byte(((vSyncOffset>>4)&0x03)<<2) |
		byte((vSyncWidth>>4)&0x03)

	// Image size in mm (527 x 296 mm)
	dst[12] = 0x0F
	dst[13] = 0x28
	dst[14] = 0x21
	dst[15] = 0x00 // H border
	dst[16] = 0x00 // V border

	// Flags: non-interlaced, digital separate sync
	flags := byte(0x18)
	if m.Flags&GUD_DISPLAY_MODE_FLAG_PHSYNC != 0 {
		flags |= 0x02
	}
	if m.Flags&GUD_DISPLAY_MODE_FLAG_PVSYNC != 0 {
		flags |= 0x04
	}
	dst[17] = flags
}
