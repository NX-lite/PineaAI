package gfx

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
)

// HitRegion maps a screen rectangle to an interactive action identifier.
type HitRegion struct {
	Rect   image.Rectangle
	Action string
	Arg    string
	Data   any
}

func MatchHit(hits []HitRegion, x, y int) (HitRegion, bool) {
	pt := image.Pt(x, y)
	for i := len(hits) - 1; i >= 0; i-- {
		if pt.In(hits[i].Rect) {
			return hits[i], true
		}
	}
	return HitRegion{}, false
}

func NewCanvas() *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, ScreenW, ScreenH))
	FillRect(img, img.Bounds(), BGPrimary)
	return img
}

func FillRect(dst *image.RGBA, r image.Rectangle, c color.RGBA) {
	if dst == nil {
		return
	}
	r = r.Intersect(dst.Bounds())
	if r.Empty() || c.A == 0 {
		return
	}
	if c.A == 255 {
		for y := r.Min.Y; y < r.Max.Y; y++ {
			off := (y-dst.Rect.Min.Y)*dst.Stride + (r.Min.X-dst.Rect.Min.X)*4
			for x := r.Min.X; x < r.Max.X; x++ {
				dst.Pix[off+0] = c.R
				dst.Pix[off+1] = c.G
				dst.Pix[off+2] = c.B
				dst.Pix[off+3] = 255
				off += 4
			}
		}
		return
	}
	a := uint32(c.A)
	inv := 255 - a
	for y := r.Min.Y; y < r.Max.Y; y++ {
		off := (y-dst.Rect.Min.Y)*dst.Stride + (r.Min.X-dst.Rect.Min.X)*4
		for x := r.Min.X; x < r.Max.X; x++ {
			dst.Pix[off+0] = byte((uint32(c.R)*a + uint32(dst.Pix[off+0])*inv) / 255)
			dst.Pix[off+1] = byte((uint32(c.G)*a + uint32(dst.Pix[off+1])*inv) / 255)
			dst.Pix[off+2] = byte((uint32(c.B)*a + uint32(dst.Pix[off+2])*inv) / 255)
			dst.Pix[off+3] = 255
			off += 4
		}
	}
}

func setPixelBlend(dst *image.RGBA, x, y int, c color.RGBA) {
	if !image.Pt(x, y).In(dst.Bounds()) || c.A == 0 {
		return
	}
	off := (y-dst.Rect.Min.Y)*dst.Stride + (x-dst.Rect.Min.X)*4
	if c.A == 255 {
		dst.Pix[off+0] = c.R
		dst.Pix[off+1] = c.G
		dst.Pix[off+2] = c.B
		dst.Pix[off+3] = 255
		return
	}
	a := uint32(c.A)
	inv := 255 - a
	dst.Pix[off+0] = byte((uint32(c.R)*a + uint32(dst.Pix[off+0])*inv) / 255)
	dst.Pix[off+1] = byte((uint32(c.G)*a + uint32(dst.Pix[off+1])*inv) / 255)
	dst.Pix[off+2] = byte((uint32(c.B)*a + uint32(dst.Pix[off+2])*inv) / 255)
	dst.Pix[off+3] = 255
}

func FillRoundedRect(dst *image.RGBA, r image.Rectangle, radius int, fill color.RGBA, border *color.RGBA, borderWidth int) {
	if dst == nil {
		return
	}
	FillRoundedRectClipped(dst, dst.Bounds(), r, radius, fill, border, borderWidth)
}

func FillRoundedRectClipped(dst *image.RGBA, clip, r image.Rectangle, radius int, fill color.RGBA, border *color.RGBA, borderWidth int) {
	if dst == nil || r.Empty() {
		return
	}
	drawClip := r.Intersect(clip).Intersect(dst.Bounds())
	if drawClip.Empty() {
		return
	}
	if radius <= 0 {
		FillRect(dst, drawClip, fill)
		if border != nil && borderWidth > 0 {
			for y := drawClip.Min.Y; y < drawClip.Max.Y; y++ {
				for x := drawClip.Min.X; x < drawClip.Max.X; x++ {
					if x < r.Min.X+borderWidth || x >= r.Max.X-borderWidth ||
						y < r.Min.Y+borderWidth || y >= r.Max.Y-borderWidth {
						setPixelBlend(dst, x, y, *border)
					}
				}
			}
		}
		return
	}
	maxR := minInt(r.Dx(), r.Dy()) / 2
	if radius > maxR {
		radius = maxR
	}
	r2 := radius * radius
	innerR := radius - borderWidth
	if innerR < 0 {
		innerR = 0
	}
	innerR2 := innerR * innerR

	for y := drawClip.Min.Y; y < drawClip.Max.Y; y++ {
		for x := drawClip.Min.X; x < drawClip.Max.X; x++ {
			dx := 0
			dy := 0
			if x < r.Min.X+radius {
				dx = (r.Min.X + radius) - x
			} else if x >= r.Max.X-radius {
				dx = x - (r.Max.X - radius - 1)
			}
			if y < r.Min.Y+radius {
				dy = (r.Min.Y + radius) - y
			} else if y >= r.Max.Y-radius {
				dy = y - (r.Max.Y - radius - 1)
			}
			dist2 := dx*dx + dy*dy
			if dx > 0 && dy > 0 && dist2 > r2 {
				continue
			}
			if border != nil && borderWidth > 0 {
				onEdge := x < r.Min.X+borderWidth || x >= r.Max.X-borderWidth ||
					y < r.Min.Y+borderWidth || y >= r.Max.Y-borderWidth ||
					(dx > 0 && dy > 0 && dist2 >= innerR2)
				if onEdge {
					setPixelBlend(dst, x, y, *border)
					continue
				}
			}
			setPixelBlend(dst, x, y, fill)
		}
	}
}

func StrokeRect(dst *image.RGBA, r image.Rectangle, c color.RGBA, w int) {
	if dst == nil || r.Empty() || w <= 0 {
		return
	}
	FillRect(dst, image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+w), c)
	FillRect(dst, image.Rect(r.Min.X, r.Max.Y-w, r.Max.X, r.Max.Y), c)
	FillRect(dst, image.Rect(r.Min.X, r.Min.Y, r.Min.X+w, r.Max.Y), c)
	FillRect(dst, image.Rect(r.Max.X-w, r.Min.Y, r.Max.X, r.Max.Y), c)
}

func FillCircle(dst *image.RGBA, cx, cy, r int, c color.RGBA) {
	if dst == nil || r <= 0 {
		return
	}
	r2 := r * r
	for y := cy - r; y <= cy+r; y++ {
		for x := cx - r; x <= cx+r; x++ {
			dx, dy := x-cx, y-cy
			if dx*dx+dy*dy <= r2 {
				setPixelBlend(dst, x, y, c)
			}
		}
	}
}

// BlitJPEG decodes jpegBytes and scales them with aspect-fit into targetRect, returning the actual drawn rect.
func BlitJPEG(dst *image.RGBA, targetRect image.Rectangle, jpegBytes []byte) (image.Rectangle, error) {
	img, err := jpeg.Decode(bytes.NewReader(jpegBytes))
	if err != nil {
		return image.Rectangle{}, err
	}
	return BlitImageFit(dst, targetRect, img), nil
}

// BlitImageFit scales src to fit inside targetRect with preserved aspect ratio.
func BlitImageFit(dst *image.RGBA, targetRect image.Rectangle, src image.Image) image.Rectangle {
	if dst == nil || src == nil || targetRect.Empty() {
		return image.Rectangle{}
	}
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw <= 0 || sh <= 0 {
		return image.Rectangle{}
	}
	tw, th := targetRect.Dx(), targetRect.Dy()
	scaleX := float64(tw) / float64(sw)
	scaleY := float64(th) / float64(sh)
	scale := scaleX
	if scaleY < scale {
		scale = scaleY
	}
	dw := maxInt(1, int(float64(sw)*scale+0.5))
	dh := maxInt(1, int(float64(sh)*scale+0.5))
	if dw > tw {
		dw = tw
	}
	if dh > th {
		dh = th
	}
	ox := targetRect.Min.X + (tw-dw)/2
	oy := targetRect.Min.Y + (th-dh)/2
	fitRect := image.Rect(ox, oy, ox+dw, oy+dh)
	drawClip := fitRect.Intersect(dst.Bounds())
	if drawClip.Empty() {
		return fitRect
	}

	switch typed := src.(type) {
	case *image.YCbCr:
		for py := drawClip.Min.Y; py < drawClip.Max.Y; py++ {
			sy := sb.Min.Y + ((py-oy)*sh)/dh
			dRow := (py-dst.Rect.Min.Y)*dst.Stride + (drawClip.Min.X-dst.Rect.Min.X)*4
			for px := drawClip.Min.X; px < drawClip.Max.X; px++ {
				sx := sb.Min.X + ((px-ox)*sw)/dw
				yi := typed.YOffset(sx, sy)
				ci := typed.COffset(sx, sy)
				r, g, b := color.YCbCrToRGB(typed.Y[yi], typed.Cb[ci], typed.Cr[ci])
				dst.Pix[dRow+0] = r
				dst.Pix[dRow+1] = g
				dst.Pix[dRow+2] = b
				dst.Pix[dRow+3] = 255
				dRow += 4
			}
		}
	case *image.RGBA:
		for py := drawClip.Min.Y; py < drawClip.Max.Y; py++ {
			sy := sb.Min.Y + ((py-oy)*sh)/dh
			dRow := (py-dst.Rect.Min.Y)*dst.Stride + (drawClip.Min.X-dst.Rect.Min.X)*4
			sRow := (sy - typed.Rect.Min.Y) * typed.Stride
			for px := drawClip.Min.X; px < drawClip.Max.X; px++ {
				sx := sb.Min.X + ((px-ox)*sw)/dw
				si := sRow + (sx-typed.Rect.Min.X)*4
				dst.Pix[dRow+0] = typed.Pix[si+0]
				dst.Pix[dRow+1] = typed.Pix[si+1]
				dst.Pix[dRow+2] = typed.Pix[si+2]
				dst.Pix[dRow+3] = 255
				dRow += 4
			}
		}
	default:
		for py := drawClip.Min.Y; py < drawClip.Max.Y; py++ {
			sy := sb.Min.Y + ((py-oy)*sh)/dh
			dRow := (py-dst.Rect.Min.Y)*dst.Stride + (drawClip.Min.X-dst.Rect.Min.X)*4
			for px := drawClip.Min.X; px < drawClip.Max.X; px++ {
				sx := sb.Min.X + ((px-ox)*sw)/dw
				r, g, b, _ := src.At(sx, sy).RGBA()
				dst.Pix[dRow+0] = byte(r >> 8)
				dst.Pix[dRow+1] = byte(g >> 8)
				dst.Pix[dRow+2] = byte(b >> 8)
				dst.Pix[dRow+3] = 255
				dRow += 4
			}
		}
	}
	return fitRect
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
