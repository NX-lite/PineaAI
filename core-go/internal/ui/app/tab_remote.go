package app

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"time"

	"pinea-core/internal/ui/gfx"
	"pinea-core/internal/ui/input"
)

var touchMouseModes = [5]struct {
	id    string
	label string
}{
	{"click", "左键"},
	{"right_click", "右键"},
	{"double_click", "双击"},
	{"drag", "拖拽"},
	{"scroll", "滚轮"},
}

var quickHotkeys = []struct {
	label string
	keys  []string
}{
	{"Esc", []string{"esc"}},
	{"Tab", []string{"tab"}},
	{"Enter", []string{"enter"}},
	{"Win", []string{"meta"}},
	{"Ctrl+C", []string{"ctrl", "c"}},
	{"Ctrl+V", []string{"ctrl", "v"}},
	{"Alt+Tab", []string{"alt", "tab"}},
}

var displayPresets = []struct {
	w, h, hz int
	label    string
}{
	{1920, 1080, 60, "1080p@60"},
	{1280, 720, 60, "720p@60"},
	{1920, 1080, 30, "1080p@30"},
	{1280, 720, 30, "720p@30"},
}

func (a *App) remotePreviewArea() image.Rectangle {
	return image.Rect(10, gfx.ContentY+40, gfx.ScreenW-10, gfx.ScreenH-gfx.BottomBarH-46)
}

func (a *App) renderRemoteTab(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	mode := a.remoteMode
	frame := a.lastFrame
	cachedSrc := a.cachedVideoSrc
	cachedImg := a.cachedVideoImg
	top := a.topology
	w, h, hz := a.dispW, a.dispH, a.dispHz
	src := a.videoSource
	a.mu.Unlock()

	// Top mode strip + Screen config button
	y0 := gfx.ContentY + 4
	x := 10
	for _, m := range touchMouseModes {
		r := image.Rect(x, y0, x+70, y0+34)
		fill := gfx.BGSurface
		border := gfx.BorderSubtle
		if m.id == mode {
			fill = gfx.AccentTealDark
			border = gfx.AccentTeal
		}
		gfx.DrawButton(img, a.fc, r, m.label, fill, gfx.TextPrimary, &border, gfx.FontSM, 7)
		*hits = append(*hits, gfx.HitRegion{Rect: r, Action: "remote_mode", Arg: m.id})
		x += 76
	}

	topText := fmt.Sprintf("屏:%s %dp@%d", mapTopologyShort(top), h, hz)
	_ = w
	scrBtn := image.Rect(396, y0, gfx.ScreenW-10, y0+34)
	gfx.DrawButton(img, a.fc, scrBtn, topText, gfx.BGElevated, gfx.AccentCyan, &gfx.AccentBlue, gfx.FontXS, 8)
	*hits = append(*hits, gfx.HitRegion{Rect: scrBtn, Action: "open_remote_screen"})

	// Preview Area
	area := a.remotePreviewArea()
	gfx.FillRoundedRect(img, area, 8, gfx.Black, &gfx.BorderSubtle, 1)
	if frame != nil && len(frame.JPEG) > 0 {
		var decoded image.Image
		if cachedSrc == frame && cachedImg != nil {
			decoded = cachedImg
		} else if dImg, err := jpeg.Decode(bytes.NewReader(frame.JPEG)); err == nil {
			decoded = dImg
			a.mu.Lock()
			a.cachedVideoSrc = frame
			a.cachedVideoImg = dImg
			a.mu.Unlock()
		}
		if decoded != nil {
			fit := gfx.BlitImageFit(img, area, decoded)
			a.mu.Lock()
			a.lastFitRect = fit
			a.mu.Unlock()
		}
	} else {
		a.mu.Lock()
		a.lastFitRect = image.Rectangle{}
		a.mu.Unlock()
		msg := "等待 USB 虚拟屏画面..."
		if src != "" {
			msg = "等待画面 (" + src + ")..."
		}
		a.fc.DrawSingleLineClipped(img, area.Inset(12), msg, gfx.FontMD, gfx.TextMuted, gfx.AlignCenter)
	}

	// Bottom Quick Hotkeys bar
	hkY := gfx.ScreenH - gfx.BottomBarH - 42
	hkW := (gfx.ScreenW - 20 - (len(quickHotkeys)-1)*5) / len(quickHotkeys)
	hx := 10
	for i, hk := range quickHotkeys {
		r := image.Rect(hx, hkY, hx+hkW, hkY+36)
		gfx.DrawButton(img, a.fc, r, hk.label, gfx.BGSurface, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontXS, 7)
		*hits = append(*hits, gfx.HitRegion{Rect: r, Action: "remote_hotkey", Arg: fmt.Sprintf("%d", i)})
		hx += hkW + 5
	}
}

func (a *App) renderRemoteScreenModal(img *image.RGBA, hits *[]gfx.HitRegion) {
	a.mu.Lock()
	top := a.topology
	w, h, hz := a.dispW, a.dispH, a.dispHz
	src := a.videoSource
	a.mu.Unlock()

	body := gfx.DrawModalFrame(img, a.fc, image.Rect(34, 42, gfx.ScreenW-34, gfx.ScreenH-38), "虚拟屏与视频源设置", gfx.AccentBlue, hits)

	a.fc.DrawSingleLineClipped(img, image.Rect(body.Min.X, body.Min.Y+2, body.Max.X, body.Min.Y+28), "显示模式 (USB 虚拟屏直切):", gfx.FontSM, gfx.TextSecondary, gfx.AlignLeft)
	y := body.Min.Y + 32
	cloneBtn := image.Rect(body.Min.X, y, body.Min.X+256, y+44)
	extendBtn := image.Rect(body.Min.X+270, y, body.Max.X, y+44)
	cFill, eFill := gfx.BGElevated, gfx.BGElevated
	cBdr, eBdr := gfx.BorderSubtle, gfx.BorderSubtle
	if top == "clone" {
		cFill, cBdr = gfx.AccentTealDark, gfx.AccentTeal
	} else {
		eFill, eBdr = gfx.AccentTealDark, gfx.AccentTeal
	}
	gfx.DrawButton(img, a.fc, cloneBtn, "同屏镜像 (Clone)", cFill, gfx.White, &cBdr, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, extendBtn, "独立虚拟副屏 (Extend)", eFill, gfx.White, &eBdr, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: cloneBtn, Action: "set_topology", Arg: "clone"},
		gfx.HitRegion{Rect: extendBtn, Action: "set_topology", Arg: "extend"},
	)

	y += 58
	a.fc.DrawSingleLineClipped(img, image.Rect(body.Min.X, y, body.Max.X, y+26), fmt.Sprintf("分辨率与刷新率 (当前 %dx%d@%dHz):", w, h, hz), gfx.FontSM, gfx.TextSecondary, gfx.AlignLeft)
	y += 30
	pw := (body.Dx() - 24) / 4
	px := body.Min.X
	for i, pr := range displayPresets {
		r := image.Rect(px, y, px+pw, y+40)
		fill := gfx.BGElevated
		bdr := gfx.BorderSubtle
		if pr.w == w && pr.h == h && pr.hz == hz {
			fill, bdr = gfx.AccentBlue, gfx.AccentCyan
		}
		gfx.DrawButton(img, a.fc, r, pr.label, fill, gfx.White, &bdr, gfx.FontXS, 7)
		*hits = append(*hits, gfx.HitRegion{Rect: r, Action: "set_disp_preset", Arg: fmt.Sprintf("%d", i)})
		px += pw + 8
	}

	y += 56
	srcBtn := image.Rect(body.Min.X, y, body.Min.X+256, y+42)
	rstBtn := image.Rect(body.Min.X+270, y, body.Max.X, y+42)
	gfx.DrawButton(img, a.fc, srcBtn, "切换视频源: "+firstNonEmpty(src, "auto"), gfx.BGSurface, gfx.TextPrimary, &gfx.BorderSubtle, gfx.FontSM, 8)
	gfx.DrawButton(img, a.fc, rstBtn, "重置鼠标视口 (Reset)", gfx.BGSurface, gfx.AccentAmber, &gfx.AccentAmber, gfx.FontSM, 8)
	*hits = append(*hits,
		gfx.HitRegion{Rect: srcBtn, Action: "cycle_video_source"},
		gfx.HitRegion{Rect: rstBtn, Action: "reset_hid_viewport"},
	)
}

func (a *App) maybeFetchVideoFrame(ctx context.Context) {
	if a.cli == nil {
		return
	}
	a.mu.Lock()
	shouldFetch := a.activeTab == TabRemote && !a.sleeping && !a.dimmed && a.activeModal == "" && len(a.pendingPerms) == 0 && !a.videoFetching
	if shouldFetch {
		a.videoFetching = true
	}
	a.mu.Unlock()
	if !shouldFetch {
		return
	}
	go func() {
		defer func() {
			a.mu.Lock()
			a.videoFetching = false
			a.mu.Unlock()
		}()
		c, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
		defer cancel()
		f, err := a.cli.GetVideoSnapshot(c)
		if err == nil && f != nil && len(f.JPEG) > 0 {
			dImg, dErr := jpeg.Decode(bytes.NewReader(f.JPEG))
			if dErr == nil && dImg != nil {
				select {
				case a.frameCh <- decodedVideoFrame{raw: f, img: dImg}:
				default:
				}
			}
		}
	}()
}

func (a *App) handleRemotePreviewTouch(ctx context.Context, te input.TouchEvent) bool {
	a.mu.Lock()
	fit := a.lastFitRect
	area := a.remotePreviewArea()
	mode := a.remoteMode
	dragActive := a.dragActive
	dragSX, dragSY := a.dragStartNX, a.dragStartNY
	a.mu.Unlock()

	target := fit
	if target.Empty() {
		target = area
	}
	pt := image.Pt(te.X, te.Y)
	if !pt.In(target) && !(dragActive && te.JustReleased) {
		return false
	}

	nx := clamp01(float64(te.X-target.Min.X) / float64(max1(target.Dx())))
	ny := clamp01(float64(te.Y-target.Min.Y) / float64(max1(target.Dy())))

	if mode == "drag" {
		if te.JustPressed {
			a.mu.Lock()
			a.dragActive = true
			a.dragStartNX = nx
			a.dragStartNY = ny
			a.mu.Unlock()
			return true
		}
		if te.JustReleased && dragActive {
			a.mu.Lock()
			a.dragActive = false
			a.mu.Unlock()
			a.sendHIDAsync(ctx, map[string]any{
				"action":  "drag",
				"start_x": dragSX, "start_y": dragSY,
				"end_x": nx, "end_y": ny,
			})
			return true
		}
		return true
	}

	if !te.JustPressed {
		return true
	}

	switch mode {
	case "scroll":
		delta := -3
		if ny < 0.5 {
			delta = 3
		}
		a.sendHIDAsync(ctx, map[string]any{"action": "scroll", "x": nx, "y": ny, "dy": delta})
	case "right_click":
		a.sendHIDAsync(ctx, map[string]any{"action": "right_click", "x": nx, "y": ny})
	case "double_click":
		a.sendHIDAsync(ctx, map[string]any{"action": "double_click", "x": nx, "y": ny})
	default:
		a.sendHIDAsync(ctx, map[string]any{"action": "click", "x": nx, "y": ny})
	}
	return true
}

func (a *App) sendHIDAsync(ctx context.Context, payload map[string]any) {
	if a.cli == nil {
		return
	}
	go func() {
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, _ = a.cli.SendHIDAction(c, payload)
	}()
}

func (a *App) dispatchRemoteHit(ctx context.Context, hit gfx.HitRegion) bool {
	switch hit.Action {
	case "remote_mode":
		a.mu.Lock()
		a.remoteMode = hit.Arg
		a.dragActive = false
		a.dirty = true
		a.mu.Unlock()
		return true
	case "open_remote_screen":
		a.mu.Lock()
		a.activeModal = "remote_screen"
		a.dirty = true
		a.mu.Unlock()
		return true
	case "remote_hotkey":
		var idx int
		fmt.Sscanf(hit.Arg, "%d", &idx)
		if idx >= 0 && idx < len(quickHotkeys) {
			a.sendHIDAsync(ctx, map[string]any{
				"action": "hotkey",
				"keys":   quickHotkeys[idx].keys,
			})
		}
		return true
	case "set_topology":
		top := hit.Arg
		a.mu.Lock()
		a.topology = top
		a.dirty = true
		a.mu.Unlock()
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, err := a.cli.SetTopology(c, top)
				if err != nil {
					a.ShowToast("切换失败: " + err.Error())
				} else {
					a.ShowToast("已切换至 " + mapTopologyShort(top))
				}
			}()
		}
		return true
	case "set_disp_preset":
		var idx int
		fmt.Sscanf(hit.Arg, "%d", &idx)
		if idx >= 0 && idx < len(displayPresets) {
			p := displayPresets[idx]
			a.mu.Lock()
			a.dispW, a.dispH, a.dispHz = p.w, p.h, p.hz
			top := a.topology
			a.dirty = true
			a.mu.Unlock()
			if a.cli != nil {
				go func() {
					c, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					_, _ = a.cli.SetDisplayConfig(c, p.w, p.h, p.hz, top)
					a.ShowToast("已协商 " + p.label)
				}()
			}
		}
		return true
	case "cycle_video_source":
		srcs := []string{"auto", "gud"}
		a.mu.Lock()
		cur := a.videoSource
		next := srcs[0]
		for i, s := range srcs {
			if s == cur {
				next = srcs[(i+1)%len(srcs)]
				break
			}
		}
		a.videoSource = next
		a.dirty = true
		a.mu.Unlock()
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				_, _ = a.cli.SetVideoSource(c, next)
			}()
		}
		return true
	case "reset_hid_viewport":
		if a.cli != nil {
			go func() {
				c, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				_ = a.cli.ResetHIDViewport(c)
				a.ShowToast("已重置 HID 视口")
			}()
		}
		return true
	}
	return false
}

func mapTopologyShort(t string) string {
	if t == "extend" {
		return "副屏"
	}
	return "镜像"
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

func max1(v int) int {
	if v < 1 {
		return 1
	}
	return v
}
