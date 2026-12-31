package windisplay

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
)

// DownscaleRGBA resizes src to (dstW, dstH) using bilinear filtering.
func DownscaleRGBA(src *image.RGBA, dstW, dstH int) *image.RGBA {
	if src == nil || dstW <= 0 || dstH <= 0 {
		return src
	}
	srcBounds := src.Bounds()
	srcW := srcBounds.Dx()
	srcH := srcBounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return src
	}
	if srcW == dstW && srcH == dstH {
		return src
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	srcPix := src.Pix
	dstPix := dst.Pix
	srcStride := src.Stride
	dstStride := dst.Stride

	scaleX := float64(srcW) / float64(dstW)
	scaleY := float64(srcH) / float64(dstH)

	for dy := 0; dy < dstH; dy++ {
		sy := (float64(dy)+0.5)*scaleY - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		if y0 >= srcH {
			y0 = srcH - 1
		}
		y1 := y0 + 1
		if y1 >= srcH {
			y1 = srcH - 1
		}
		fy := sy - float64(y0)
		if fy < 0 {
			fy = 0
		}
		iy0 := (srcBounds.Min.Y + y0 - srcBounds.Min.Y) * srcStride
		iy1 := (srcBounds.Min.Y + y1 - srcBounds.Min.Y) * srcStride
		dstRow := dy * dstStride

		for dx := 0; dx < dstW; dx++ {
			sx := (float64(dx)+0.5)*scaleX - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			if x0 >= srcW {
				x0 = srcW - 1
			}
			x1 := x0 + 1
			if x1 >= srcW {
				x1 = srcW - 1
			}
			fx := sx - float64(x0)
			if fx < 0 {
				fx = 0
			}

			off00 := iy0 + x0*4
			off10 := iy0 + x1*4
			off01 := iy1 + x0*4
			off11 := iy1 + x1*4

			w00 := (1 - fx) * (1 - fy)
			w10 := fx * (1 - fy)
			w01 := (1 - fx) * fy
			w11 := fx * fy

			dOff := dstRow + dx*4
			dstPix[dOff+0] = uint8(float64(srcPix[off00+0])*w00 + float64(srcPix[off10+0])*w10 + float64(srcPix[off01+0])*w01 + float64(srcPix[off11+0])*w11 + 0.5)
			dstPix[dOff+1] = uint8(float64(srcPix[off00+1])*w00 + float64(srcPix[off10+1])*w10 + float64(srcPix[off01+1])*w01 + float64(srcPix[off11+1])*w11 + 0.5)
			dstPix[dOff+2] = uint8(float64(srcPix[off00+2])*w00 + float64(srcPix[off10+2])*w10 + float64(srcPix[off01+2])*w01 + float64(srcPix[off11+2])*w11 + 0.5)
			dstPix[dOff+3] = 255
		}
	}

	return dst
}

// EncodeJPEG encodes an image as JPEG with quality clamped to [1, 100].
func EncodeJPEG(img image.Image, quality int) ([]byte, error) {
	if img == nil {
		return nil, fmt.Errorf("encode jpeg: nil image")
	}
	if quality < 1 {
		quality = 1
	} else if quality > 100 {
		quality = 100
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// EncodeAndFitJPEG downscales img to fit within (maxW, maxH) and encodes it as JPEG <= PNVDMaxPayload.
func EncodeAndFitJPEG(img *image.RGBA, quality, maxW, maxH int) ([]byte, int, int, error) {
	if img == nil {
		return nil, 0, 0, fmt.Errorf("encode frame: nil image")
	}
	srcW := img.Bounds().Dx()
	srcH := img.Bounds().Dy()
	fitW, fitH := FitDimensions(srcW, srcH, maxW, maxH)
	if fitW <= 0 || fitH <= 0 {
		return nil, 0, 0, fmt.Errorf("encode frame: invalid dimensions %dx%d", srcW, srcH)
	}

	scaled := DownscaleRGBA(img, fitW, fitH)
	q := quality
	if q < 1 {
		q = 75
	} else if q > 100 {
		q = 100
	}

	for {
		data, err := EncodeJPEG(scaled, q)
		if err != nil {
			return nil, 0, 0, err
		}
		if len(data) <= PNVDMaxPayload || q <= 25 {
			if len(data) > PNVDMaxPayload {
				return nil, 0, 0, fmt.Errorf("encode frame: jpeg size %d exceeds limit %d", len(data), PNVDMaxPayload)
			}
			return data, fitW, fitH, nil
		}
		q -= 15
		if q < 25 {
			q = 25
		}
	}
}
