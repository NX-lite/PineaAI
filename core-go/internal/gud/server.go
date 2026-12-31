package gud

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
)

type displayConfigResponse struct {
	OK              bool   `json:"ok,omitempty"`
	Width           uint16 `json:"width"`
	Height          uint16 `json:"height"`
	RefreshHz       uint16 `json:"refresh_hz"`
	StreamMaxWidth  uint16 `json:"stream_max_width"`
	StreamMaxHeight uint16 `json:"stream_max_height"`
	Topology        string `json:"topology"`
	TopologyCode    uint8  `json:"topology_code"`
	ConfigSeq       uint8  `json:"config_seq"`
	MaxRefreshHz    uint16 `json:"max_refresh_hz"`
}

func toDisplayConfigResponse(cfg PNIBDisplayConfig, includeOK bool) displayConfigResponse {
	return displayConfigResponse{
		OK:              includeOK,
		Width:           cfg.DesiredWidth,
		Height:          cfg.DesiredHeight,
		RefreshHz:       cfg.DesiredRefreshHz,
		StreamMaxWidth:  cfg.StreamMaxWidth,
		StreamMaxHeight: cfg.StreamMaxHeight,
		Topology:        PNIBTopologyName(cfg.DesiredTopology),
		TopologyCode:    cfg.DesiredTopology,
		ConfigSeq:       cfg.ConfigSeq,
		MaxRefreshHz:    cfg.MaxRefreshHz,
	}
}

type displayConfigRequest struct {
	Width           *int    `json:"width"`
	Height          *int    `json:"height"`
	RefreshHz       *int    `json:"refresh_hz"`
	StreamMaxWidth  *int    `json:"stream_max_width"`
	StreamMaxHeight *int    `json:"stream_max_height"`
	MaxRefreshHz    *int    `json:"max_refresh_hz"`
	Topology        *string `json:"topology"`
	TopologyCode    *uint8  `json:"topology_code"`
}

type topologyRequest struct {
	Topology        string `json:"topology"`
	Width           *int   `json:"width"`
	Height          *int   `json:"height"`
	RefreshHz       *int   `json:"refresh_hz"`
	StreamMaxWidth  *int   `json:"stream_max_width"`
	StreamMaxHeight *int   `json:"stream_max_height"`
	MaxRefreshHz    *int   `json:"max_refresh_hz"`
}

type statusResponse struct {
	OK               bool                  `json:"ok"`
	Connected        bool                  `json:"connected"`
	ConnectionEpoch  uint64                `json:"connection_epoch"`
	BaselineComplete bool                  `json:"baseline_complete"`
	FrameSeq         uint64                `json:"frame_seq"`
	Mode             string                `json:"mode"`
	Protocol         string                `json:"protocol"`
	Width            int                   `json:"width"`
	Height           int                   `json:"height"`
	PixelFormat      string                `json:"pixel_format"`
	Frames           int64                 `json:"frames"`
	LastFrameTS      float64               `json:"last_frame_ts"`
	RSSMB            float64               `json:"rss_mb"`
	DesiredTopology  string                `json:"desired_topology"`
	ConfigSeq        uint8                 `json:"config_seq"`
	DisplayConfig    displayConfigResponse `json:"display_config"`
}

type errorResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// NewHandler builds the HTTP handler implementing /status, /frame.jpg,
// /display-config, and /topology.
func NewHandler(fb *Framebuffer) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, errorResponse{OK: false, Error: "method not allowed"})
			return
		}
		st := fb.Status()
		writeJSON(w, http.StatusOK, statusResponse{
			OK:               true,
			Connected:        st.Connected,
			ConnectionEpoch:  st.ConnectionEpoch,
			BaselineComplete: st.BaselineComplete,
			FrameSeq:         st.FrameSeq,
			Mode:             st.Mode,
			Protocol:         st.Protocol,
			Width:            st.Width,
			Height:           st.Height,
			PixelFormat:      st.PixelFormat.String(),
			Frames:           st.Frames,
			LastFrameTS:      st.LastFrameTS,
			RSSMB:            readRSSMB(),
			DesiredTopology:  PNIBTopologyName(st.DisplayConfig.DesiredTopology),
			ConfigSeq:        st.DisplayConfig.ConfigSeq,
			DisplayConfig:    toDisplayConfigResponse(st.DisplayConfig, false),
		})
	})

	mux.HandleFunc("/display-config", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, toDisplayConfigResponse(fb.DisplayConfig(), true))
		case http.MethodPost:
			var req displayConfigRequest
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			if err := dec.Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, errorResponse{OK: false, Error: err.Error()})
				return
			}
			upd := DisplayConfigUpdate{
				DesiredWidth:     req.Width,
				DesiredHeight:    req.Height,
				DesiredRefreshHz: req.RefreshHz,
				StreamMaxWidth:   req.StreamMaxWidth,
				StreamMaxHeight:  req.StreamMaxHeight,
				MaxRefreshHz:     req.MaxRefreshHz,
				DesiredTopology:  req.TopologyCode,
			}
			if req.Topology != nil {
				code, err := ParsePNIBTopology(strings.ToLower(strings.TrimSpace(*req.Topology)))
				if err != nil {
					writeJSON(w, http.StatusBadRequest, errorResponse{OK: false, Error: err.Error()})
					return
				}
				upd.DesiredTopology = &code
			}
			cfg, err := fb.SetDisplayConfig(upd)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, errorResponse{OK: false, Error: err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, toDisplayConfigResponse(cfg, true))
		default:
			writeJSON(w, http.StatusMethodNotAllowed, errorResponse{OK: false, Error: "method not allowed"})
		}
	})

	mux.HandleFunc("/topology", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, errorResponse{OK: false, Error: "method not allowed"})
			return
		}
		var req topologyRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		if err := dec.Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{OK: false, Error: err.Error()})
			return
		}
		name := strings.ToLower(strings.TrimSpace(req.Topology))
		if name != "clone" && name != "extend" && name != "internal" {
			writeJSON(w, http.StatusBadRequest, errorResponse{OK: false, Error: "topology must be clone, extend, or internal"})
			return
		}
		code, _ := ParsePNIBTopology(name)
		cfg, err := fb.SetDisplayConfig(DisplayConfigUpdate{
			DesiredWidth:     req.Width,
			DesiredHeight:    req.Height,
			DesiredRefreshHz: req.RefreshHz,
			StreamMaxWidth:   req.StreamMaxWidth,
			StreamMaxHeight:  req.StreamMaxHeight,
			MaxRefreshHz:     req.MaxRefreshHz,
			DesiredTopology:  &code,
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorResponse{OK: false, Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, toDisplayConfigResponse(cfg, true))
	})

	mux.HandleFunc("/frame.jpg", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, errorResponse{OK: false, Error: "method not allowed"})
			return
		}
		snap, err := fb.FrameJPEG()
		if err != nil {
			errMsg := err.Error()
			switch {
			case errors.Is(err, ErrDisconnected):
				errMsg = "disconnected"
			case errors.Is(err, ErrBaselineIncomplete), errors.Is(err, ErrNoFrame):
				errMsg = "baseline_incomplete"
			}
			writeJSON(w, http.StatusServiceUnavailable, errorResponse{OK: false, Error: errMsg})
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("X-Frame-Width", strconv.Itoa(snap.Width))
		w.Header().Set("X-Frame-Height", strconv.Itoa(snap.Height))
		w.Header().Set("X-Frame-Timestamp", strconv.FormatFloat(snap.Timestamp, 'f', 6, 64))
		w.Header().Set("X-Connection-Epoch", strconv.FormatUint(snap.ConnectionEpoch, 10))
		w.Header().Set("X-Frame-Seq", strconv.FormatUint(snap.FrameSeq, 10))
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(snap.JPEG)
	})

	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func readRSSMB() float64 {
	// /proc/self/statm field 1 reports resident set pages on Linux.
	if data, err := os.ReadFile("/proc/self/statm"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) >= 2 {
			if pages, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				bytesRSS := float64(pages) * float64(os.Getpagesize())
				return math.Round((bytesRSS/(1024*1024))*100) / 100
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return math.Round((float64(ms.Sys)/(1024*1024))*100) / 100
}
