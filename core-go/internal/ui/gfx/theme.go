package gfx

import "image/color"

const (
	ScreenW    = 640
	ScreenH    = 480
	TopBarH    = 50
	BottomBarH = 52
	ContentY   = TopBarH
	ContentH   = ScreenH - TopBarH - BottomBarH // 378

	// Semantic font sizes calibrated for 2.4" 640x480 readability (~333 PPI).
	FontXS = 15
	FontSM = 16
	FontMD = 18
	FontLG = 20
	FontXL = 24
)

var (
	BGPrimary      = color.RGBA{R: 15, G: 23, B: 42, A: 255}
	BGSurface      = color.RGBA{R: 30, G: 41, B: 59, A: 255}
	BGElevated     = color.RGBA{R: 51, G: 65, B: 85, A: 255}
	BGInput        = color.RGBA{R: 20, G: 29, B: 47, A: 255}
	BGHeader       = color.RGBA{R: 11, G: 17, B: 32, A: 255}
	TextPrimary    = color.RGBA{R: 248, G: 250, B: 252, A: 255}
	TextSecondary  = color.RGBA{R: 148, G: 163, B: 184, A: 255}
	TextMuted      = color.RGBA{R: 100, G: 116, B: 139, A: 255}
	AccentTeal     = color.RGBA{R: 20, G: 184, B: 166, A: 255}
	AccentTealDark = color.RGBA{R: 15, G: 118, B: 110, A: 255}
	AccentCyan     = color.RGBA{R: 56, G: 189, B: 248, A: 255}
	AccentBlue     = color.RGBA{R: 59, G: 130, B: 246, A: 255}
	AccentGreen    = color.RGBA{R: 34, G: 197, B: 94, A: 255}
	AccentAmber    = color.RGBA{R: 245, G: 158, B: 11, A: 255}
	DangerRed      = color.RGBA{R: 239, G: 68, B: 68, A: 255}
	DangerDark     = color.RGBA{R: 127, G: 29, B: 29, A: 255}
	BorderSubtle   = color.RGBA{R: 71, G: 85, B: 105, A: 255}
	White          = color.RGBA{R: 255, G: 255, B: 255, A: 255}
	Black          = color.RGBA{R: 0, G: 0, B: 0, A: 255}
)
