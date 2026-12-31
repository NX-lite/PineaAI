package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"pinea-core/internal/gud"
	"pinea-core/internal/v2"
)

// VideoFrame holds a captured JPEG frame and metadata.
type VideoFrame struct {
	JPEG      []byte
	Width     int
	Height    int
	Timestamp float64
	Source    string
}

// VideoConfig mirrors <data_dir>/video.json.
type VideoConfig struct {
	Source          string `json:"source"`
	FPS             int    `json:"fps"`
	Width           int    `json:"width"`
	Height          int    `json:"height"`
	Quality         int    `json:"quality"`
	PreferredDevice string `json:"preferred_device,omitempty"`
	Topology        string `json:"topology,omitempty"`
}

func DefaultVideoConfig() VideoConfig {
	return VideoConfig{
		Source:   "gud",
		FPS:      20,
		Width:    1280,
		Height:   800,
		Quality:  75,
		Topology: "clone",
	}
}

type VideoOptions struct {
	Mode      string // "auto", "ffs", "remote"
	FFSDir    string
	RemoteURL string
	Config    VideoConfig
	OnDisconn func()
}

// VideoService provides zero-copy USB FunctionFS GUD frames or HTTP loopback frames from pinea-gud.
type VideoService struct {
	mu              sync.Mutex
	mode            string
	ffsDir          string
	remoteURL       string
	httpClient      *http.Client
	cfg             VideoConfig
	fb              *gud.Framebuffer
	ffs             *gud.FFSDevice
	ffsCancel       context.CancelFunc
	source          string
	desiredTopology string
	screenRole      v2.DisplayRole
	connGeneration  int
	layoutRevision  int
	captureSeq      int
	lastConnected   bool
	onDisconnect    func()
}

func NewVideoService(opts VideoOptions) *VideoService {
	cfg := opts.Config
	if cfg.Width <= 0 {
		cfg.Width = 1280
	}
	if cfg.Height <= 0 {
		cfg.Height = 800
	}
	if cfg.Quality <= 0 {
		cfg.Quality = 75
	}
	if cfg.FPS <= 0 {
		cfg.FPS = 20
	}
	if cfg.Source == "" {
		cfg.Source = "gud"
	}
	if cfg.Topology == "" {
		cfg.Topology = "clone"
	}

	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "auto"
	}
	remoteURL := strings.TrimRight(strings.TrimSpace(opts.RemoteURL), "/")
	if remoteURL == "" {
		remoteURL = "http://127.0.0.1:4097"
	}
	ffsDir := strings.TrimSpace(opts.FFSDir)
	if ffsDir == "" {
		ffsDir = "/dev/usb-ffs/gud"
	}

	fb := gud.NewFramebuffer(cfg.Width, cfg.Height, cfg.Quality, "idle")
	topoCode, err := gud.ParsePNIBTopology(cfg.Topology)
	if err == nil {
		_, _ = fb.SetDisplayConfig(gud.DisplayConfigUpdate{
			DesiredTopology: &topoCode,
			StreamMaxWidth:  &cfg.Width,
			StreamMaxHeight: &cfg.Height,
			MaxRefreshHz:    &cfg.FPS,
		})
	}

	vs := &VideoService{
		mode:            mode,
		ffsDir:          ffsDir,
		remoteURL:       remoteURL,
		httpClient:      &http.Client{Timeout: 2 * time.Second},
		cfg:             cfg,
		fb:              fb,
		source:          cfg.Source,
		desiredTopology: cfg.Topology,
		screenRole:      v2.DisplayPrimaryIndependent,
		connGeneration:  1,
		layoutRevision:  1,
		onDisconnect:    opts.OnDisconn,
	}

	switch mode {
	case "ffs":
		vs.tryStartFFS()
	case "auto":
		if st, err := os.Stat(ffsDir); err == nil && st.IsDir() {
			if vs.tryStartFFS() {
				vs.mode = "ffs"
				return vs
			}
		}
		if vs.probeRemote() {
			vs.mode = "remote"
		} else {
			vs.mode = "ffs"
		}
	case "remote":
		// use remote URL
	default:
		vs.mode = "remote"
	}
	return vs
}

func (v *VideoService) tryStartFFS() bool {
	ep0Path := strings.TrimRight(v.ffsDir, "/") + "/ep0"
	if _, err := os.Stat(ep0Path); err != nil {
		return false
	}
	dev := gud.NewFFSDeviceWithProtocol(v.ffsDir, v.fb, gud.ProtocolAuto)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- dev.Run(ctx)
	}()
	select {
	case <-errCh:
		cancel()
		return false
	case <-time.After(60 * time.Millisecond):
	}
	v.ffs = dev
	v.ffsCancel = cancel
	v.lastConnected = v.fb.Status().Connected
	return true
}

func (v *VideoService) probeRemote() bool {
	resp, err := v.httpClient.Get(v.remoteURL + "/status")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (v *VideoService) Close() {
	v.mu.Lock()
	cancel := v.ffsCancel
	v.ffs = nil
	v.ffsCancel = nil
	v.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (v *VideoService) Framebuffer() *gud.Framebuffer { return v.fb }

func (v *VideoService) CurrentSource() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.source
}

func (v *VideoService) SetSource(src string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(src))
	switch norm {
	case "gud", "auto":
		v.mu.Lock()
		v.source = norm
		v.mu.Unlock()
		return norm, nil
	default:
		return "", fmt.Errorf("unsupported video source in v2: %s", src)
	}
}

func (v *VideoService) ConnectionGeneration() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.connGeneration
}

func (v *VideoService) ScreenRole() v2.DisplayRole {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.screenRole
}

func (v *VideoService) CheckConnectionTransition() {
	if v.ffs == nil {
		return
	}
	st := v.fb.Status()
	v.mu.Lock()
	was := v.lastConnected
	v.lastConnected = st.Connected
	if was && !st.Connected {
		v.connGeneration++
		cb := v.onDisconnect
		v.mu.Unlock()
		if cb != nil {
			cb()
		}
		return
	}
	if !was && st.Connected {
		v.connGeneration++
	}
	v.mu.Unlock()
}

func (v *VideoService) GetDisplayConfig() map[string]any {
	v.mu.Lock()
	mode := v.mode
	remoteURL := v.remoteURL
	desired := v.desiredTopology
	v.mu.Unlock()

	if mode == "remote" {
		if resp, err := v.httpClient.Get(remoteURL + "/display-config"); err == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var m map[string]any
				if json.NewDecoder(resp.Body).Decode(&m) == nil {
					return m
				}
			}
		}
	}
	dc := v.fb.DisplayConfig()
	topo := gud.PNIBTopologyName(dc.DesiredTopology)
	if topo == "" {
		topo = desired
	}
	return map[string]any{
		"width":             int(dc.DesiredWidth),
		"height":            int(dc.DesiredHeight),
		"refresh_hz":        int(dc.DesiredRefreshHz),
		"topology":          topo,
		"stream_max_width":  int(dc.StreamMaxWidth),
		"stream_max_height": int(dc.StreamMaxHeight),
		"max_refresh_hz":    int(dc.MaxRefreshHz),
		"config_seq":        int(dc.ConfigSeq),
	}
}

func (v *VideoService) SetDisplayConfig(width, height, refreshHz *int, topology *string, streamMaxW, streamMaxH, maxRefresh *int) (map[string]any, error) {
	v.mu.Lock()
	mode := v.mode
	remoteURL := v.remoteURL
	v.mu.Unlock()

	var upd gud.DisplayConfigUpdate
	if width != nil {
		upd.DesiredWidth = width
	}
	if height != nil {
		upd.DesiredHeight = height
	}
	if refreshHz != nil {
		upd.DesiredRefreshHz = refreshHz
	}
	if streamMaxW != nil {
		upd.StreamMaxWidth = streamMaxW
	}
	if streamMaxH != nil {
		upd.StreamMaxHeight = streamMaxH
	}
	if maxRefresh != nil {
		upd.MaxRefreshHz = maxRefresh
	}
	if topology != nil {
		code, err := gud.ParsePNIBTopology(*topology)
		if err != nil {
			return nil, err
		}
		upd.DesiredTopology = &code
		v.mu.Lock()
		v.desiredTopology = gud.PNIBTopologyName(code)
		if code == gud.PNIBTopologyExtend {
			v.screenRole = v2.DisplayVirtualSecondary
		} else {
			v.screenRole = v2.DisplayPrimaryIndependent
		}
		v.mu.Unlock()
	}

	if mode == "remote" {
		bodyMap := map[string]any{}
		if width != nil {
			bodyMap["width"] = *width
		}
		if height != nil {
			bodyMap["height"] = *height
		}
		if refreshHz != nil {
			bodyMap["refresh_hz"] = *refreshHz
		}
		if topology != nil {
			bodyMap["topology"] = *topology
		}
		if streamMaxW != nil {
			bodyMap["stream_max_width"] = *streamMaxW
		}
		if streamMaxH != nil {
			bodyMap["stream_max_height"] = *streamMaxH
		}
		if maxRefresh != nil {
			bodyMap["max_refresh_hz"] = *maxRefresh
		}
		raw, _ := json.Marshal(bodyMap)
		if resp, err := v.httpClient.Post(remoteURL+"/display-config", "application/json", bytes.NewReader(raw)); err == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var res map[string]any
				if json.NewDecoder(resp.Body).Decode(&res) == nil {
					return res, nil
				}
			}
		}
	}

	dc, err := v.fb.SetDisplayConfig(upd)
	if err != nil {
		return nil, err
	}
	topo := gud.PNIBTopologyName(dc.DesiredTopology)
	return map[string]any{
		"width":             int(dc.DesiredWidth),
		"height":            int(dc.DesiredHeight),
		"refresh_hz":        int(dc.DesiredRefreshHz),
		"topology":          topo,
		"stream_max_width":  int(dc.StreamMaxWidth),
		"stream_max_height": int(dc.StreamMaxHeight),
		"max_refresh_hz":    int(dc.MaxRefreshHz),
		"config_seq":        int(dc.ConfigSeq),
	}, nil
}

func (v *VideoService) StatusMetadata() map[string]any {
	dc := v.GetDisplayConfig()
	st := v.fb.Status()
	v.mu.Lock()
	mode := v.mode
	src := v.source
	topo := v.desiredTopology
	role := v.screenRole
	gen := v.connGeneration
	v.mu.Unlock()

	gudConnected := st.Connected
	baseline := st.BaselineComplete || st.Frames > 0
	connEpoch := st.ConnectionEpoch
	vidProto := st.Protocol
	w, h := st.Width, st.Height
	seq := st.FrameSeq
	var remoteRaw map[string]any

	if mode == "remote" {
		if resp, err := v.httpClient.Get(v.remoteURL + "/status"); err == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var m map[string]any
				if json.NewDecoder(resp.Body).Decode(&m) == nil && m != nil {
					remoteRaw = m
					if b, ok := m["connected"].(bool); ok {
						gudConnected = b
					}
					if b, ok := m["baseline_complete"].(bool); ok {
						baseline = b
					}
					if p, ok := m["protocol"].(string); ok && p != "" {
						vidProto = p
					}
					if e := intFromAnyVal(m["connection_epoch"]); e > 0 {
						connEpoch = uint64(e)
					}
					if rw := intFromAnyVal(m["width"]); rw > 0 {
						w = rw
					}
					if rh := intFromAnyVal(m["height"]); rh > 0 {
						h = rh
					}
					if fs := intFromAnyVal(m["frame_seq"]); fs > 0 {
						seq = uint64(fs)
					} else if fs := intFromAnyVal(m["sequence"]); fs > 0 {
						seq = uint64(fs)
					}
				}
			}
		}
	}

	hidReady := baseline
	hidBlockReason := ""
	if !hidReady {
		if !gudConnected {
			hidBlockReason = "gud_disconnected"
		} else {
			hidBlockReason = "gud_baseline_incomplete"
		}
	}
	if w <= 0 {
		w = v.cfg.Width
	}
	if h <= 0 {
		h = v.cfg.Height
	}
	if topo == "" {
		if dcTopo, ok := dc["topology"].(string); ok && dcTopo != "" {
			topo = dcTopo
		} else {
			topo = "clone"
		}
	}
	out := map[string]any{
		"source":                src,
		"video_sources":         []string{"gud"},
		"mode":                  mode,
		"connected":             gudConnected,
		"gud_connected":         gudConnected,
		"baseline_complete":     baseline,
		"has_frame":             baseline,
		"native_usb_kvm":        true,
		"connection_epoch":      connEpoch,
		"protocol":              vidProto,
		"video_protocol":        vidProto,
		"width":                 w,
		"height":                h,
		"sequence":              seq,
		"topology":              topo,
		"desired_topology":      topo,
		"config_seq":            intFromAnyVal(dc["config_seq"]),
		"display_role":          string(role),
		"connection_generation": gen,
		"display_config":        dc,
		"hid_ready":             hidReady,
		"hid_block_reason":      hidBlockReason,
	}
	for k, val := range remoteRaw {
		if _, exists := out[k]; !exists {
			out[k] = val
		}
	}
	return out
}

func (v *VideoService) GetSnapshot(sourceOverride string) (VideoFrame, error) {
	v.mu.Lock()
	src := v.source
	if strings.TrimSpace(sourceOverride) != "" {
		src = strings.ToLower(strings.TrimSpace(sourceOverride))
	}
	mode := v.mode
	remoteURL := v.remoteURL
	wDef, hDef := v.cfg.Width, v.cfg.Height
	v.mu.Unlock()

	if src != "gud" && src != "auto" && src != "" {
		return VideoFrame{}, fmt.Errorf("unsupported video source: %s", src)
	}

	if mode == "remote" {
		resp, err := v.httpClient.Get(remoteURL + "/frame.jpg")
		if err != nil {
			return VideoFrame{}, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return VideoFrame{}, fmt.Errorf("remote gud returned HTTP %d", resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
		if err != nil || len(data) == 0 {
			return VideoFrame{}, errors.New("empty frame from remote gud")
		}
		w, h := wDef, hDef
		if cfg, err := jpeg.DecodeConfig(bytes.NewReader(data)); err == nil && cfg.Width > 0 {
			w, h = cfg.Width, cfg.Height
		}
		return VideoFrame{
			JPEG:      data,
			Width:     w,
			Height:    h,
			Timestamp: float64(time.Now().UnixNano()) / 1e9,
			Source:    "gud",
		}, nil
	}

	snap, err := v.fb.FrameJPEG()
	if err != nil {
		return VideoFrame{}, err
	}
	return VideoFrame{
		JPEG:      snap.JPEG,
		Width:     snap.Width,
		Height:    snap.Height,
		Timestamp: snap.Timestamp,
		Source:    "gud",
	}, nil
}

func (v *VideoService) GetSnapshotWithMeta(sourceOverride string) (VideoFrame, v2.ScreenFrameMeta, error) {
	frame, err := v.GetSnapshot(sourceOverride)
	if err != nil {
		return VideoFrame{}, v2.ScreenFrameMeta{}, err
	}
	v.mu.Lock()
	v.captureSeq++
	seq := v.captureSeq
	role := v.screenRole
	gen := v.connGeneration
	layRev := v.layoutRevision
	v.mu.Unlock()

	meta := v2.ScreenFrameMeta{
		FrameID:               fmt.Sprintf("frm_%d", seq),
		Source:                frame.Source,
		DisplayRole:           role,
		TargetID:              "pc_primary",
		ScreenID:              "screen_0",
		ConnectionGeneration:  gen,
		LayoutRevision:        layRev,
		ViewportRevision:      1,
		CalibrationRevision:   1,
		CaptureSeq:            seq,
		CapturedAtMS:          int64(frame.Timestamp * 1000),
		Width:                 frame.Width,
		Height:                frame.Height,
		PixelFormat:           "jpeg",
		ReconstructedComplete: true,
	}
	return frame, meta, nil
}

// CompressSnapshotForLLM keeps snapshots compact (<= 480 KiB) for FreeHand context efficiency.
func CompressSnapshotForLLM(raw []byte, width, height int) ([]byte, int, int) {
	if len(raw) <= 480*1024 && width <= 1600 {
		return raw, width, height
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return raw, width, height
	}
	b := img.Bounds()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err == nil && buf.Len() > 0 {
		return buf.Bytes(), b.Dx(), b.Dy()
	}
	return raw, width, height
}
