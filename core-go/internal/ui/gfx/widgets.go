package gfx

import (
	"image"
	"image/color"
)

var TabNames = [4]string{"语音对话", "远控预览", "软键盘", "设置中心"}

func DrawButton(dst *image.RGBA, fc *FontCache, r image.Rectangle, label string, fill, textCol color.RGBA, border *color.RGBA, fontSize int, radius int) {
	if border == nil {
		b := BorderSubtle
		border = &b
	}
	FillRoundedRect(dst, r, radius, fill, border, 1)
	if label != "" && fc != nil {
		inner := image.Rect(r.Min.X+5, r.Min.Y+2, r.Max.X-5, r.Max.Y-2)
		fc.DrawSingleLineClipped(dst, inner, label, fontSize, textCol, AlignCenter)
	}
}

func DrawBadge(dst *image.RGBA, fc *FontCache, x, y int, label string, bg, fg color.RGBA, fontSize int) int {
	return DrawBadgeMax(dst, fc, x, y, ScreenW-x-8, label, bg, fg, fontSize)
}

func DrawBadgeMax(dst *image.RGBA, fc *FontCache, x, y, maxW int, label string, bg, fg color.RGBA, fontSize int) int {
	if maxW <= 16 {
		return 0
	}
	lbl := fc.TruncateText(label, fontSize, maxW-16)
	w, h := fc.MeasureText(lbl, fontSize)
	bw := minInt(maxW, w+16)
	bh := h + 8
	r := image.Rect(x, y, x+bw, y+bh)
	FillRoundedRect(dst, r, 6, bg, nil, 0)
	fc.DrawSingleLineClipped(dst, r.Inset(2), lbl, fontSize, fg, AlignCenter)
	return bw
}

// TopBarState drives rendering of the persistent header.
type TopBarState struct {
	Online      bool
	ActiveModel string
	RunState    string
	EStop       bool
	PendingPerm bool
	RightTag    string
}

func DrawTopBar(dst *image.RGBA, fc *FontCache, st TopBarState, hits *[]HitRegion) {
	FillRect(dst, image.Rect(0, 0, ScreenW, TopBarH), BGHeader)
	FillRect(dst, image.Rect(0, TopBarH-1, ScreenW, TopBarH), BorderSubtle)

	dotCol := DangerRed
	if st.Online {
		dotCol = AccentGreen
	}
	FillCircle(dst, 18, TopBarH/2, 5, dotCol)

	title := "松果AI"
	if st.RightTag != "" {
		title = title + "·" + st.RightTag
	}
	titleRect := image.Rect(30, 4, 198, TopBarH-4)
	fc.DrawSingleLineClipped(dst, titleRect, title, FontLG, TextPrimary, AlignLeft)

	// Center model/state pill
	pillText := st.ActiveModel
	if pillText == "" {
		pillText = "就绪"
	}
	if st.RunState != "" && st.RunState != "idle" && st.RunState != "completed" {
		pillText = "[" + st.RunState + "] " + pillText
	}
	pillRect := image.Rect(202, 8, 472, TopBarH-8)
	pillCol := BGSurface
	if st.PendingPerm {
		pillCol = AccentAmber
	}
	pillTextCol := TextSecondary
	if st.PendingPerm {
		pillTextCol = Black
	}
	FillRoundedRect(dst, pillRect, 8, pillCol, &BorderSubtle, 1)
	fc.DrawSingleLineClipped(dst, pillRect.Inset(4), pillText, FontSM, pillTextCol, AlignCenter)
	if hits != nil {
		*hits = append(*hits, HitRegion{Rect: pillRect, Action: "topbar_status"})
	}

	// Right E-Stop / Resume button
	estopRect := image.Rect(480, 7, ScreenW-10, TopBarH-7)
	if st.EStop {
		DrawButton(dst, fc, estopRect, "恢复急停", AccentAmber, Black, &AccentAmber, FontSM, 8)
		if hits != nil {
			*hits = append(*hits, HitRegion{Rect: estopRect, Action: "toggle_estop"})
		}
	} else {
		DrawButton(dst, fc, estopRect, "急停 STOP", DangerDark, TextPrimary, &DangerRed, FontSM, 8)
		if hits != nil {
			*hits = append(*hits, HitRegion{Rect: estopRect, Action: "toggle_estop"})
		}
	}
}

func DrawBottomTabs(dst *image.RGBA, fc *FontCache, activeTab int, pendingPerm bool, hits *[]HitRegion) {
	y0 := ScreenH - BottomBarH
	FillRect(dst, image.Rect(0, y0, ScreenW, ScreenH), BGHeader)
	FillRect(dst, image.Rect(0, y0, ScreenW, y0+1), BorderSubtle)

	tabW := ScreenW / 4
	for i := 0; i < 4; i++ {
		x0 := i * tabW
		x1 := x0 + tabW
		if i == 3 {
			x1 = ScreenW
		}
		r := image.Rect(x0+4, y0+5, x1-4, ScreenH-5)
		if i == activeTab {
			FillRoundedRect(dst, r, 8, AccentTealDark, &AccentTeal, 1)
			fc.DrawSingleLineClipped(dst, r.Inset(4), TabNames[i], FontMD, White, AlignCenter)
		} else {
			FillRoundedRect(dst, r, 8, BGHeader, nil, 0)
			fc.DrawSingleLineClipped(dst, r.Inset(4), TabNames[i], FontMD, TextSecondary, AlignCenter)
		}
		if i == 0 && pendingPerm {
			FillCircle(dst, r.Max.X-10, r.Min.Y+10, 5, AccentAmber)
		}
		if hits != nil {
			*hits = append(*hits, HitRegion{
				Rect:   image.Rect(x0, y0, x1, ScreenH),
				Action: "switch_tab",
				Arg:    string(rune('0' + i)),
			})
		}
	}
}

func DrawModalFrame(dst *image.RGBA, fc *FontCache, rect image.Rectangle, title string, borderCol color.RGBA, hits *[]HitRegion) image.Rectangle {
	// Dark translucent scrim
	FillRect(dst, image.Rect(0, 0, ScreenW, ScreenH), color.RGBA{R: 5, G: 8, B: 18, A: 190})
	FillRoundedRect(dst, rect, 12, BGSurface, &borderCol, 2)
	hdrH := 44
	hdr := image.Rect(rect.Min.X+2, rect.Min.Y+2, rect.Max.X-2, rect.Min.Y+hdrH)
	FillRect(dst, hdr, BGHeader)
	FillRect(dst, image.Rect(rect.Min.X+2, rect.Min.Y+hdrH, rect.Max.X-2, rect.Min.Y+hdrH+1), BorderSubtle)
	titleRect := image.Rect(rect.Min.X+14, rect.Min.Y+4, rect.Max.X-54, rect.Min.Y+hdrH-2)
	fc.DrawSingleLineClipped(dst, titleRect, title, FontLG, TextPrimary, AlignLeft)
	closeRect := image.Rect(rect.Max.X-46, rect.Min.Y+6, rect.Max.X-8, rect.Min.Y+hdrH-4)
	DrawButton(dst, fc, closeRect, "×", BGElevated, TextPrimary, &BorderSubtle, FontLG, 6)
	if hits != nil {
		*hits = append(*hits, HitRegion{Rect: closeRect, Action: "close_modal"})
	}
	return image.Rect(rect.Min.X+12, rect.Min.Y+hdrH+6, rect.Max.X-12, rect.Max.Y-12)
}
