package gud

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestProtocolConstants(t *testing.T) {
	cases := []struct {
		name string
		got  uint8
		want uint8
	}{
		{"GUD_REQ_GET_STATUS", GUD_REQ_GET_STATUS, 0x00},
		{"GUD_REQ_GET_DESCRIPTOR", GUD_REQ_GET_DESCRIPTOR, 0x01},
		{"GUD_REQ_GET_FORMATS", GUD_REQ_GET_FORMATS, 0x40},
		{"GUD_REQ_GET_PROPERTIES", GUD_REQ_GET_PROPERTIES, 0x41},
		{"GUD_REQ_GET_CONNECTORS", GUD_REQ_GET_CONNECTORS, 0x50},
		{"GUD_REQ_GET_CONNECTOR_PROPERTIES", GUD_REQ_GET_CONNECTOR_PROPERTIES, 0x51},
		{"GUD_REQ_GET_CONNECTOR_TV_MODE_VALUES", GUD_REQ_GET_CONNECTOR_TV_MODE_VALUES, 0x52},
		{"GUD_REQ_SET_CONNECTOR_FORCE_DETECT", GUD_REQ_SET_CONNECTOR_FORCE_DETECT, 0x53},
		{"GUD_REQ_GET_CONNECTOR_STATUS", GUD_REQ_GET_CONNECTOR_STATUS, 0x54},
		{"GUD_REQ_GET_CONNECTOR_MODES", GUD_REQ_GET_CONNECTOR_MODES, 0x55},
		{"GUD_REQ_GET_CONNECTOR_EDID", GUD_REQ_GET_CONNECTOR_EDID, 0x56},
		{"GUD_REQ_SET_BUFFER", GUD_REQ_SET_BUFFER, 0x60},
		{"GUD_REQ_SET_STATE_CHECK", GUD_REQ_SET_STATE_CHECK, 0x61},
		{"GUD_REQ_SET_STATE_COMMIT", GUD_REQ_SET_STATE_COMMIT, 0x62},
		{"GUD_REQ_SET_CONTROLLER_ENABLE", GUD_REQ_SET_CONTROLLER_ENABLE, 0x63},
		{"GUD_REQ_SET_DISPLAY_ENABLE", GUD_REQ_SET_DISPLAY_ENABLE, 0x64},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = 0x%02x, want 0x%02x", tc.name, tc.got, tc.want)
		}
	}
	if GUD_PIXEL_FORMAT_RGB565 != 0x40 || GUD_PIXEL_FORMAT_RGB888 != 0x50 || GUD_PIXEL_FORMAT_XRGB8888 != 0x80 {
		t.Fatalf("unexpected pixel format constants")
	}
	if GUD_COMPRESSION_LZ4 != 0x01 {
		t.Fatalf("GUD_COMPRESSION_LZ4 = 0x%02x, want 0x01", GUD_COMPRESSION_LZ4)
	}
}

func TestDisplayDescriptorCodec(t *testing.T) {
	in := DisplayDescriptor{
		Magic:         GUD_DISPLAY_MAGIC,
		Version:       GUD_PROTOCOL_VER,
		Flags:         GUD_DISPLAY_FLAG_STATUS_ON_SET,
		Compression:   GUD_COMPRESSION_LZ4,
		MaxBufferSize: 16 << 20,
		MinWidth:      320,
		MaxWidth:      4096,
		MinHeight:     240,
		MaxHeight:     4096,
	}
	raw := in.Encode()
	if len(raw) != DisplayDescriptorSize {
		t.Fatalf("encoded length = %d, want %d", len(raw), DisplayDescriptorSize)
	}
	got, err := DecodeDisplayDescriptor(raw)
	if err != nil {
		t.Fatalf("DecodeDisplayDescriptor failed: %v", err)
	}
	if got != in {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", got, in)
	}
	if _, err := DecodeDisplayDescriptor(raw[:DisplayDescriptorSize-1]); err == nil {
		t.Fatalf("expected error on short descriptor")
	}
}

func TestConnectorAndPropertyCodecs(t *testing.T) {
	conn := ConnectorDescriptor{ConnectorType: GUD_CONNECTOR_TYPE_HDMIA, Flags: GUD_CONNECTOR_FLAGS_POLL_STATUS}
	cRaw := conn.Encode()
	if len(cRaw) != ConnectorDescriptorSize {
		t.Fatalf("connector length = %d, want %d", len(cRaw), ConnectorDescriptorSize)
	}
	cGot, err := DecodeConnectorDescriptor(cRaw)
	if err != nil || cGot != conn {
		t.Fatalf("connector round-trip failed: got %+v, err=%v", cGot, err)
	}

	prop := Property{Prop: 0x0102, Val: 0x1122334455667788}
	pRaw := prop.Encode()
	if len(pRaw) != PropertySize {
		t.Fatalf("property length = %d, want %d", len(pRaw), PropertySize)
	}
	pGot, err := DecodeProperty(pRaw)
	if err != nil || pGot != prop {
		t.Fatalf("property round-trip failed: got %+v, err=%v", pGot, err)
	}
}

func TestSetBufferAndStateCodecs(t *testing.T) {
	req := SetBufferReq{
		X:                12,
		Y:                34,
		Width:            160,
		Height:           90,
		Length:           160 * 90 * 2,
		Compression:      GUD_COMPRESSION_LZ4,
		CompressedLength: 420,
	}
	raw := req.Encode()
	if len(raw) != SetBufferReqSize {
		t.Fatalf("SetBufferReq encoded length = %d, want %d", len(raw), SetBufferReqSize)
	}
	got, err := DecodeSetBufferReq(raw)
	if err != nil || got != req {
		t.Fatalf("SetBufferReq round-trip failed: got %+v, err=%v", got, err)
	}

	modes := StandardDisplayModes(1920, 1080)
	if len(modes) != 3 {
		t.Fatalf("expected 3 standard modes, got %d", len(modes))
	}
	if modes[0].HDisplay != 1920 || modes[0].VDisplay != 1080 {
		t.Fatalf("expected preferred mode 1920x1080 first, got %dx%d", modes[0].HDisplay, modes[0].VDisplay)
	}

	state := StateReq{
		Mode:       modes[0],
		Format:     GUD_PIXEL_FORMAT_XRGB8888,
		Connector:  0,
		Properties: []Property{{Prop: 7, Val: 99}},
	}
	sRaw := state.Encode()
	sGot, err := DecodeStateReq(sRaw)
	if err != nil {
		t.Fatalf("DecodeStateReq failed: %v", err)
	}
	if sGot.Mode != state.Mode || sGot.Format != state.Format || sGot.Connector != state.Connector || len(sGot.Properties) != 1 || sGot.Properties[0] != state.Properties[0] {
		t.Fatalf("StateReq round-trip mismatch: got %+v, want %+v", sGot, state)
	}
	if _, err := DecodeStateReq(sRaw[:len(sRaw)-1]); err == nil {
		t.Fatalf("expected error for misaligned trailing property bytes")
	}
}

func TestBuildEDID(t *testing.T) {
	edid := BuildEDID(1280, 720)
	if len(edid) != EDIDSize {
		t.Fatalf("EDID length = %d, want %d", len(edid), EDIDSize)
	}
	wantHeader := []byte{0x00, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x00}
	if !bytes.Equal(edid[:8], wantHeader) {
		t.Fatalf("invalid EDID header: %x", edid[:8])
	}
	if edid[18] != 1 || edid[19] != 3 {
		t.Fatalf("unexpected EDID version %d.%d, want 1.3", edid[18], edid[19])
	}
	var sum uint8
	for _, b := range edid {
		sum += b
	}
	if sum != 0 {
		t.Fatalf("invalid EDID checksum: sum mod 256 = %d, want 0", sum)
	}
	pclk := binary.LittleEndian.Uint16(edid[54:56])
	if pclk != 7425 {
		t.Fatalf("preferred DTD pixel clock = %d, want 7425 (74.25 MHz)", pclk)
	}
}

func TestParseProtocol(t *testing.T) {
	cases := []struct {
		in      string
		want    Protocol
		wantErr bool
	}{
		{"", ProtocolAuto, false},
		{"auto", ProtocolAuto, false},
		{"gud", ProtocolGUD, false},
		{"idd-bulk", ProtocolIDDBulk, false},
		{"IDD-BULK", ProtocolIDDBulk, false},
		{"unknown", "", true},
	}
	for _, tc := range cases {
		got, err := ParseProtocol(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseProtocol(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseProtocol(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
