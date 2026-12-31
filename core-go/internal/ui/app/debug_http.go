package app

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"time"

	"pinea-core/internal/ui/input"
)

// InjectTouch delivers a synthetic TouchEvent into the live App event loop.
func (a *App) InjectTouch(te input.TouchEvent) {
	select {
	case a.injectTouchCh <- te:
	default:
	}
}

// InjectTap delivers a press + brief hold + release sequence at (x, y).
func (a *App) InjectTap(x, y int) {
	a.InjectTouch(input.TouchEvent{X: x, Y: y, Pressed: true, JustPressed: true})
	time.Sleep(35 * time.Millisecond)
	a.InjectTouch(input.TouchEvent{X: x, Y: y, Pressed: false, JustReleased: true})
}

// InjectKey delivers a synthetic external keyboard event into the live App event loop.
func (a *App) InjectKey(ke input.KeyEvent) {
	select {
	case a.injectKeyCh <- ke:
	default:
	}
}

// InjectButton delivers a synthetic GPIO button event into the live App event loop.
func (a *App) InjectButton(be input.ButtonEvent) {
	select {
	case a.injectBtnCh <- be:
	default:
	}
}

// StateSnapshot returns the current live UI state and clickable HitRegions.
func (a *App) StateSnapshot() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()

	hitsOut := make([]map[string]any, 0, len(a.hits))
	for _, h := range a.hits {
		hitsOut = append(hitsOut, map[string]any{
			"action": h.Action,
			"arg":    h.Arg,
			"x0":     h.Rect.Min.X,
			"y0":     h.Rect.Min.Y,
			"x1":     h.Rect.Max.X,
			"y1":     h.Rect.Max.Y,
			"cx":     (h.Rect.Min.X + h.Rect.Max.X) / 2,
			"cy":     (h.Rect.Min.Y + h.Rect.Max.Y) / 2,
		})
	}
	permsOut := make([]map[string]any, 0, len(a.pendingPerms))
	for _, p := range a.pendingPerms {
		permsOut = append(permsOut, map[string]any{
			"perm_id": p.ID,
			"label":   p.Label,
			"summary": p.Summary,
			"risk":    p.Risk,
		})
	}
	toast := ""
	if a.toastMsg != "" && time.Now().Before(a.toastUntil) {
		toast = a.toastMsg
	}
	return map[string]any{
		"ok":                true,
		"active_tab":        a.activeTab,
		"settings_subtab":   a.settingsSubtab,
		"active_modal":      a.activeModal,
		"online":            a.online,
		"estop":             a.estop,
		"backlight_pct":     a.backlightPct,
		"dimmed":            a.dimmed,
		"sleeping":          a.sleeping,
		"toast":             toast,
		"active_model":      a.activeModel,
		"run_state":         a.runState,
		"active_run_id":     a.activeRunID,
		"active_session_id": a.activeSessID,
		"pending_perms":     permsOut,
		"topology":          a.topology,
		"disp_w":            a.dispW,
		"disp_h":            a.dispH,
		"disp_hz":           a.dispHz,
		"remote_mode":       a.remoteMode,
		"kbd_mode":          a.kbdMode,
		"kbd_local_target":  a.kbdLocalTarget,
		"kbd_ctrl":          a.kbdCtrl,
		"kbd_alt":           a.kbdAlt,
		"kbd_shift":         a.kbdShift,
		"kbd_meta":          a.kbdMeta,
		"text_input_buf":    a.textInputBuf,
		"lan_mcp_enabled":   a.lanMCPEnabled,
		"control_mode":      a.controlMode,
		"video_source":      a.videoSource,
		"has_video_frame":   a.lastFrame != nil && len(a.lastFrame.JPEG) > 0,
		"chat_count":        len(a.chatItems),
		"sessions_count":    len(a.sessions),
		"accounts_count":    len(a.accounts),
		"hits":              hitsOut,
	}
}

// LatestScreenshotPNG encodes the most recently rendered 640x480 canvas to PNG.
func (a *App) LatestScreenshotPNG() ([]byte, error) {
	a.renderMu.Lock()
	a.mu.Lock()
	canvas := a.lastCanvas
	a.mu.Unlock()
	var cp *image.RGBA
	if canvas != nil {
		cp = image.NewRGBA(canvas.Bounds())
		copy(cp.Pix, canvas.Pix)
	} else {
		rendered, _ := a.renderFrameLocked()
		cp = image.NewRGBA(rendered.Bounds())
		copy(cp.Pix, rendered.Pix)
	}
	a.renderMu.Unlock()

	var buf bytes.Buffer
	if err := png.Encode(&buf, cp); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// RegisterHTTPHandlers mounts localhost-only UI state, screenshot, and input injection endpoints.
func (a *App) RegisterHTTPHandlers(mux *http.ServeMux) {
	if mux == nil || a == nil {
		return
	}
	mux.HandleFunc("GET /api/v1/ui/state", func(w http.ResponseWriter, r *http.Request) {
		_ = r
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.StateSnapshot())
	})
	mux.HandleFunc("GET /api/v1/ui/screenshot.png", func(w http.ResponseWriter, r *http.Request) {
		_ = r
		b, err := a.LatestScreenshotPNG()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("POST /api/v1/ui/touch", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 16*1024))
		var req struct {
			X            int   `json:"x"`
			Y            int   `json:"y"`
			Tap          bool  `json:"tap"`
			Pressed      *bool `json:"pressed"`
			JustPressed  bool  `json:"just_pressed"`
			JustReleased bool  `json:"just_released"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Tap || (req.Pressed == nil && !req.JustPressed && !req.JustReleased) {
			a.InjectTap(req.X, req.Y)
		} else {
			pr := false
			if req.Pressed != nil {
				pr = *req.Pressed
			} else if req.JustPressed {
				pr = true
			}
			a.InjectTouch(input.TouchEvent{
				X:            req.X,
				Y:            req.Y,
				Pressed:      pr,
				JustPressed:  req.JustPressed,
				JustReleased: req.JustReleased,
			})
		}
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.StateSnapshot())
	})
	mux.HandleFunc("POST /api/v1/ui/key", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 16*1024))
		var req struct {
			Key       string `json:"key"`
			Text      string `json:"text"`
			Ctrl      bool   `json:"ctrl"`
			Alt       bool   `json:"alt"`
			Shift     bool   `json:"shift"`
			Meta      bool   `json:"meta"`
			Button    bool   `json:"button"`
			LongPress bool   `json:"long_press"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Button {
			a.InjectButton(input.ButtonEvent{Code: 116, Pressed: true, LongPress: req.LongPress})
			if !req.LongPress {
				time.Sleep(25 * time.Millisecond)
				a.InjectButton(input.ButtonEvent{Code: 116, Pressed: false})
			}
		} else {
			a.InjectKey(input.KeyEvent{
				Key:     req.Key,
				Text:    req.Text,
				Ctrl:    req.Ctrl,
				Alt:     req.Alt,
				Shift:   req.Shift,
				Meta:    req.Meta,
				Pressed: true,
			})
		}
		time.Sleep(35 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.StateSnapshot())
	})
}

// UIControlHandler returns an http.Handler serving /api/v1/ui/* endpoints.
func UIControlHandler(a *App) http.Handler {
	mux := http.NewServeMux()
	a.RegisterHTTPHandlers(mux)
	return mux
}
