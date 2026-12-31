package voice

import (
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// Handler exposes /api/v1/voice/{speak,interrupt,test,status} for pinea-gateway forwarding.
func Handler(p *Pipeline) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/voice/speak", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 256*1024))
		var req struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(body, &req)
		if p != nil && req.Text != "" {
			p.Speak(req.Text)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "text": req.Text})
	})
	mux.HandleFunc("POST /api/v1/voice/interrupt", func(w http.ResponseWriter, r *http.Request) {
		_ = r
		if p != nil {
			p.Interrupt()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/v1/voice/config", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 256*1024))
		var patch map[string]any
		if err := json.Unmarshal(body, &patch); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if p != nil && patch != nil {
			p.ApplyConfig(patch)
		}
		var st Status
		if p != nil {
			st = p.Status()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": st})
	})
	mux.HandleFunc("POST /api/v1/voice/test", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64*1024))
		var req struct {
			Target     string `json:"target"`
			Text       string `json:"text"`
			DurationMs int    `json:"duration_ms"`
		}
		_ = json.Unmarshal(body, &req)
		if p == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "voice pipeline unavailable"})
			return
		}
		switch req.Target {
		case "asr":
			var (
				res map[string]any
				err error
			)
			if req.DurationMs > 0 {
				res, err = p.TestASRWithDuration(r.Context(), time.Duration(req.DurationMs)*time.Millisecond)
			} else {
				res, err = p.TestASR(r.Context())
			}
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			res["status"] = p.Status()
			writeJSON(w, http.StatusOK, res)
		case "tts":
			res, err := p.TestTTS(r.Context(), req.Text)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			res["status"] = p.Status()
			writeJSON(w, http.StatusOK, res)
		default:
			if err := p.TestBeep(); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": p.Status()})
		}
	})
	mux.HandleFunc("GET /api/v1/voice/status", func(w http.ResponseWriter, r *http.Request) {
		_ = r
		if p == nil {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": p.Status()})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
