package windisplay

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// MonitorInfo describes a physical or virtual display output in Windows virtual desktop coordinates.
type MonitorInfo struct {
	Index       int    `json:"index"`
	Name        string `json:"name"`
	AdapterName string `json:"adapter_name"`
	X           int    `json:"x"`
	Y           int    `json:"y"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	IsPrimary   bool   `json:"is_primary"`
	IsVirtual   bool   `json:"is_virtual"`
}

// VirtualDesktopBounds represents the combined Windows multi-monitor coordinate space.
type VirtualDesktopBounds struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

var virtualAdapterPatterns = []string{
	"virtual display",
	"iddsampledriver",
	"mtt",
	"indirect display",
	"sudovda",
	"parsec",
	"silicon motion",
	"instantview",
	"smi usb",
	"sm768",
	"sm770",
	"displaylink",
}

// DetectVirtualAdapter reports whether an adapter or device name matches known virtual or USB display drivers.
func DetectVirtualAdapter(adapterOrDeviceName string) bool {
	lower := strings.ToLower(adapterOrDeviceName)
	if lower == "" {
		return false
	}
	for _, pattern := range virtualAdapterPatterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

// SelectMonitor picks a monitor using "auto-virtual" priority or a numeric index string.
func SelectMonitor(monitors []MonitorInfo, mode string) (MonitorInfo, error) {
	if len(monitors) == 0 {
		return MonitorInfo{}, errors.New("no monitors available")
	}

	normalized := strings.TrimSpace(mode)
	if normalized == "" || normalized == "auto-virtual" {
		for _, m := range monitors {
			if m.IsVirtual {
				return m, nil
			}
		}
		for _, m := range monitors {
			if !m.IsPrimary {
				return m, nil
			}
		}
		for _, m := range monitors {
			if m.IsPrimary {
				return m, nil
			}
		}
		return monitors[0], nil
	}

	idx, err := strconv.Atoi(normalized)
	if err != nil {
		return MonitorInfo{}, fmt.Errorf("invalid monitor selector %q", mode)
	}
	if idx < 0 {
		return MonitorInfo{}, fmt.Errorf("monitor index %d out of range", idx)
	}

	if idx < len(monitors) && monitors[idx].Index == idx {
		return monitors[idx], nil
	}
	for _, m := range monitors {
		if m.Index == idx {
			return m, nil
		}
	}
	if idx < len(monitors) {
		return monitors[idx], nil
	}
	return MonitorInfo{}, fmt.Errorf("monitor index %d out of range (have %d monitors)", idx, len(monitors))
}

// ComputeViewport normalizes a monitor rectangle inside the Windows virtual desktop to [0.0, 1.0].
// It returns active=false when the monitor covers the full virtual desktop (0, 0, 1, 1).
func ComputeViewport(mon MonitorInfo, desktop VirtualDesktopBounds) (x, y, w, h float64, active bool) {
	if desktop.Width <= 0 || desktop.Height <= 0 || mon.Width <= 0 || mon.Height <= 0 {
		return 0, 0, 1, 1, false
	}

	if mon.X == desktop.X && mon.Y == desktop.Y && mon.Width == desktop.Width && mon.Height == desktop.Height {
		return 0, 0, 1, 1, false
	}

	x = clamp01(float64(mon.X-desktop.X) / float64(desktop.Width))
	y = clamp01(float64(mon.Y-desktop.Y) / float64(desktop.Height))
	w = clamp01(float64(mon.Width) / float64(desktop.Width))
	h = clamp01(float64(mon.Height) / float64(desktop.Height))

	if x+w > 1.0 {
		w = math.Max(0, 1.0-x)
	}
	if y+h > 1.0 {
		h = math.Max(0, 1.0-y)
	}

	const eps = 1e-6
	if x <= eps && y <= eps && w >= 1.0-eps && h >= 1.0-eps {
		return 0, 0, 1, 1, false
	}
	return x, y, w, h, true
}

// FitDimensions scales (w, h) proportionally to fit within (maxW, maxH) and strictly <= 4096.
func FitDimensions(w, h, maxW, maxH int) (int, int) {
	if w <= 0 || h <= 0 {
		return 0, 0
	}

	limitW := maxW
	if limitW <= 0 || limitW > PNVDMaxDimension {
		limitW = PNVDMaxDimension
	}
	limitH := maxH
	if limitH <= 0 || limitH > PNVDMaxDimension {
		limitH = PNVDMaxDimension
	}

	if w <= limitW && h <= limitH {
		return w, h
	}

	scaleW := float64(limitW) / float64(w)
	scaleH := float64(limitH) / float64(h)
	scale := math.Min(scaleW, scaleH)

	outW := int(math.Round(float64(w) * scale))
	outH := int(math.Round(float64(h) * scale))
	if outW < 1 {
		outW = 1
	} else if outW > limitW {
		outW = limitW
	}
	if outH < 1 {
		outH = 1
	} else if outH > limitH {
		outH = limitH
	}
	return outW, outH
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
