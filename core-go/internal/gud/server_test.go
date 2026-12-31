package gud

import (
	"bytes"
	"encoding/json"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
)

func TestHTTPStatusAndFrameEndpoints(t *testing.T) {
	fb := NewFramebuffer(64, 48, 75, "ffs")
	handler := NewHandler(fb)

	// While disconnected, /frame.jpg must return 503 with error="disconnected".
	disconnRec := httptest.NewRecorder()
	handler.ServeHTTP(disconnRec, httptest.NewRequest(http.MethodGet, "/frame.jpg", nil))
	if disconnRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /frame.jpg disconnected: status = %d, want 503", disconnRec.Code)
	}
	var disconnBody errorResponse
	if err := json.Unmarshal(disconnRec.Body.Bytes(), &disconnBody); err != nil {
		t.Fatalf("503 response not valid JSON: %v", err)
	}
	if disconnBody.OK || disconnBody.Error != "disconnected" {
		t.Fatalf("expected error='disconnected', got %+v", disconnBody)
	}

	// Connected but before any frame arrives, /frame.jpg must return 503 baseline_incomplete.
	fb.SetConnected(true)
	req := httptest.NewRequest(http.MethodGet, "/frame.jpg", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /frame.jpg before frame: status = %d, want 503", rec.Code)
	}
	var errBody errorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("503 response not valid JSON: %v", err)
	}
	if errBody.OK || errBody.Error != "baseline_incomplete" {
		t.Fatalf("expected ok=false error='baseline_incomplete', got %+v", errBody)
	}

	// Check /status before frames.
	sReq := httptest.NewRequest(http.MethodGet, "/status", nil)
	sRec := httptest.NewRecorder()
	handler.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusOK {
		t.Fatalf("GET /status: code = %d, want 200", sRec.Code)
	}
	var st statusResponse
	if err := json.Unmarshal(sRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("invalid /status JSON: %v", err)
	}
	if !st.OK || !st.Connected || st.ConnectionEpoch != 1 || st.BaselineComplete || st.FrameSeq != 0 ||
		st.Mode != "ffs" || st.Protocol != "auto" || st.Width != 64 || st.Height != 48 ||
		st.PixelFormat != "RGB565" || st.Frames != 0 || st.RSSMB <= 0 {
		t.Fatalf("unexpected /status payload: %+v", st)
	}

	// Partial dirty-rect before full baseline must keep baseline_complete=false and /frame.jpg returning 503.
	raw := bytes.Repeat([]byte{0x00, 0xF8}, 32*24)
	comp := CompressLZ4Block(raw)
	if err := fb.ApplyBuffer(SetBufferReq{
		X:                8,
		Y:                8,
		Width:            32,
		Height:           24,
		Length:           uint32(len(raw)),
		Compression:      GUD_COMPRESSION_LZ4,
		CompressedLength: uint32(len(comp)),
	}, comp); err != nil {
		t.Fatalf("partial ApplyBuffer failed: %v", err)
	}
	partialRec := httptest.NewRecorder()
	handler.ServeHTTP(partialRec, httptest.NewRequest(http.MethodGet, "/frame.jpg", nil))
	if partialRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /frame.jpg after partial rect: code = %d, want 503", partialRec.Code)
	}

	// Full-frame update covering (0, 0, 64, 48) completes baseline and enables /frame.jpg 200.
	fullRaw := bytes.Repeat([]byte{0xE0, 0x07}, 64*48)
	fullComp := CompressLZ4Block(fullRaw)
	if err := fb.ApplyBuffer(SetBufferReq{
		X:                0,
		Y:                0,
		Width:            64,
		Height:           48,
		Length:           uint32(len(fullRaw)),
		Compression:      GUD_COMPRESSION_LZ4,
		CompressedLength: uint32(len(fullComp)),
	}, fullComp); err != nil {
		t.Fatalf("full ApplyBuffer failed: %v", err)
	}

	fReq := httptest.NewRequest(http.MethodGet, "/frame.jpg", nil)
	fRec := httptest.NewRecorder()
	handler.ServeHTTP(fRec, fReq)
	if fRec.Code != http.StatusOK {
		t.Fatalf("GET /frame.jpg after full baseline: code = %d, want 200", fRec.Code)
	}
	if ct := fRec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("Content-Type = %q, want image/jpeg", ct)
	}
	if fRec.Header().Get("X-Frame-Width") != "64" || fRec.Header().Get("X-Frame-Height") != "48" {
		t.Fatalf("unexpected dimension headers: w=%s h=%s",
			fRec.Header().Get("X-Frame-Width"), fRec.Header().Get("X-Frame-Height"))
	}
	if fRec.Header().Get("X-Connection-Epoch") != "1" || fRec.Header().Get("X-Frame-Seq") != "2" {
		t.Fatalf("unexpected epoch/seq headers: epoch=%s seq=%s",
			fRec.Header().Get("X-Connection-Epoch"), fRec.Header().Get("X-Frame-Seq"))
	}
	ts, err := strconv.ParseFloat(fRec.Header().Get("X-Frame-Timestamp"), 64)
	if err != nil || ts <= 0 {
		t.Fatalf("invalid X-Frame-Timestamp %q: %v", fRec.Header().Get("X-Frame-Timestamp"), err)
	}
	img, err := jpeg.Decode(bytes.NewReader(fRec.Body.Bytes()))
	if err != nil {
		t.Fatalf("invalid JPEG body: %v", err)
	}
	if img.Bounds().Dx() != 64 || img.Bounds().Dy() != 48 {
		t.Fatalf("decoded JPEG bounds = %v, want 64x48", img.Bounds())
	}

	// Disconnect must purge stale cached frame and return 503 disconnected.
	fb.SetConnected(false)
	afterDisconn := httptest.NewRecorder()
	handler.ServeHTTP(afterDisconn, httptest.NewRequest(http.MethodGet, "/frame.jpg", nil))
	if afterDisconn.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /frame.jpg after disconnect: code = %d, want 503", afterDisconn.Code)
	}
	var afterErr errorResponse
	if err := json.Unmarshal(afterDisconn.Body.Bytes(), &afterErr); err != nil || afterErr.Error != "disconnected" {
		t.Fatalf("expected error='disconnected' after disconnect, got %+v (err=%v)", afterErr, err)
	}

	sAfter := httptest.NewRecorder()
	handler.ServeHTTP(sAfter, httptest.NewRequest(http.MethodGet, "/status", nil))
	var stAfter statusResponse
	if err := json.Unmarshal(sAfter.Body.Bytes(), &stAfter); err != nil {
		t.Fatalf("invalid /status JSON after disconnect: %v", err)
	}
	if stAfter.Connected || stAfter.ConnectionEpoch != 2 || stAfter.BaselineComplete {
		t.Fatalf("unexpected /status after disconnect: %+v", stAfter)
	}

	// Non-GET requests should return 405.
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/status", nil))
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /status = %d, want 405", postRec.Code)
	}
}

func TestHTTPConcurrencyRace(t *testing.T) {
	fb := NewFramebuffer(64, 48, 70, "ffs")
	fb.SetConnected(true)
	fullRaw := bytes.Repeat([]byte{0xE0, 0x07}, 64*48)
	_ = fb.ApplyBuffer(SetBufferReq{
		X: 0, Y: 0, Width: 64, Height: 48, Length: uint32(len(fullRaw)),
	}, fullRaw)

	handler := NewHandler(fb)
	raw := bytes.Repeat([]byte{0xE0, 0x07}, 16*16)
	comp := CompressLZ4Block(raw)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 25; i++ {
			_ = fb.ApplyBuffer(SetBufferReq{
				X:                0,
				Y:                0,
				Width:            16,
				Height:           16,
				Length:           uint32(len(raw)),
				Compression:      GUD_COMPRESSION_LZ4,
				CompressedLength: uint32(len(comp)),
			}, comp)
		}
	}()
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				rec1 := httptest.NewRecorder()
				handler.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/status", nil))
				rec2 := httptest.NewRecorder()
				handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/frame.jpg", nil))
			}
		}()
	}
	wg.Wait()
}

func TestHTTPDisplayConfigAndTopologyEndpoints(t *testing.T) {
	fb := NewFramebuffer(1280, 720, 75, "ffs")
	handler := NewHandler(fb)

	getRec := httptest.NewRecorder()
	handler.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/display-config", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /display-config = %d, want 200", getRec.Code)
	}
	var cfg displayConfigResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &cfg); err != nil {
		t.Fatalf("GET /display-config invalid JSON: %v", err)
	}
	if !cfg.OK || cfg.Width != 1920 || cfg.Height != 1080 || cfg.RefreshHz != 60 ||
		cfg.Topology != "clone" || cfg.ConfigSeq != 1 || cfg.StreamMaxWidth != 1280 || cfg.StreamMaxHeight != 720 {
		t.Fatalf("unexpected default /display-config: %+v", cfg)
	}

	postRec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/display-config",
		bytes.NewBufferString(`{"width":1280,"height":720,"refresh_hz":30,"topology":"extend"}`))
	handler.ServeHTTP(postRec, req)
	if postRec.Code != http.StatusOK {
		t.Fatalf("POST /display-config = %d, want 200 (%s)", postRec.Code, postRec.Body.String())
	}
	var upd displayConfigResponse
	if err := json.Unmarshal(postRec.Body.Bytes(), &upd); err != nil {
		t.Fatalf("POST /display-config invalid JSON: %v", err)
	}
	if !upd.OK || upd.Width != 1280 || upd.Height != 720 || upd.RefreshHz != 30 ||
		upd.Topology != "extend" || upd.TopologyCode != PNIBTopologyExtend || upd.ConfigSeq != 2 {
		t.Fatalf("unexpected updated /display-config: %+v", upd)
	}

	topoRec := httptest.NewRecorder()
	handler.ServeHTTP(topoRec, httptest.NewRequest(http.MethodPost, "/topology",
		bytes.NewBufferString(`{"topology":"internal"}`)))
	if topoRec.Code != http.StatusOK {
		t.Fatalf("POST /topology = %d, want 200", topoRec.Code)
	}
	var topoCfg displayConfigResponse
	_ = json.Unmarshal(topoRec.Body.Bytes(), &topoCfg)
	if topoCfg.Topology != "internal" || topoCfg.TopologyCode != PNIBTopologyInternal || topoCfg.ConfigSeq != 3 {
		t.Fatalf("unexpected /topology response: %+v", topoCfg)
	}

	// Verify /status reflects desired_topology, config_seq, and display_config.
	sRec := httptest.NewRecorder()
	handler.ServeHTTP(sRec, httptest.NewRequest(http.MethodGet, "/status", nil))
	var st statusResponse
	if err := json.Unmarshal(sRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("GET /status invalid JSON: %v", err)
	}
	if st.DesiredTopology != "internal" || st.ConfigSeq != 3 || st.DisplayConfig.Topology != "internal" || st.DisplayConfig.ConfigSeq != 3 {
		t.Fatalf("unexpected /status config fields: %+v", st)
	}

	// Invalid inputs rejected with 400.
	badCfg := httptest.NewRecorder()
	handler.ServeHTTP(badCfg, httptest.NewRequest(http.MethodPost, "/display-config", bytes.NewBufferString(`{"width":100}`)))
	if badCfg.Code != http.StatusBadRequest {
		t.Fatalf("POST /display-config invalid width = %d, want 400", badCfg.Code)
	}
	badTopo := httptest.NewRecorder()
	handler.ServeHTTP(badTopo, httptest.NewRequest(http.MethodPost, "/topology", bytes.NewBufferString(`{"topology":"bad"}`)))
	if badTopo.Code != http.StatusBadRequest {
		t.Fatalf("POST /topology invalid = %d, want 400", badTopo.Code)
	}
}
