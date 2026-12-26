package img

import (
	"image"
	"image/draw"
	"math"
)

// uprightDims returns the displayed (EXIF-upright) dimensions for a stored
// image of size w×h with the given EXIF orientation (1..8). Orientations 5..8
// swap width and height.
func uprightDims(w, h, orient int) (int, int) {
	if orient >= 5 && orient <= 8 {
		return h, w
	}
	return w, h
}

// orientMap maps an upright pixel coordinate (ux, uy) back to the stored pixel
// coordinate (sx, sy) in a W×H stored image for EXIF orientation 1..8.
func orientMap(orient, W, H, ux, uy int) (int, int) {
	switch orient {
	case 2:
		return W - 1 - ux, uy
	case 3:
		return W - 1 - ux, H - 1 - uy
	case 4:
		return ux, H - 1 - uy
	case 5:
		return uy, ux
	case 6:
		return uy, H - 1 - ux
	case 7:
		return W - 1 - uy, H - 1 - ux
	case 8:
		return W - 1 - uy, ux
	default:
		return ux, uy
	}
}

// orientMapF is the floating-point counterpart of orientMap.
func orientMapF(orient, W, H int, ux, uy float64) (float64, float64) {
	w, h := float64(W), float64(H)
	switch orient {
	case 2:
		return w - 1 - ux, uy
	case 3:
		return w - 1 - ux, h - 1 - uy
	case 4:
		return ux, h - 1 - uy
	case 5:
		return uy, ux
	case 6:
		return uy, h - 1 - ux
	case 7:
		return w - 1 - uy, h - 1 - ux
	case 8:
		return w - 1 - uy, ux
	default:
		return ux, uy
	}
}

// orientRect maps an upright half-open rectangle [ux0,ux1)×[uy0,uy1) to the
// corresponding stored rectangle. Every EXIF orientation is axis-aligned, so
// an upright rectangle always maps to a stored rectangle (possibly mirrored).
func orientRect(orient, W, H, ux0, uy0, ux1, uy1 int) (sx0, sy0, sx1, sy1 int) {
	switch orient {
	case 2:
		return W - ux1, uy0, W - ux0, uy1
	case 3:
		return W - ux1, H - uy1, W - ux0, H - uy0
	case 4:
		return ux0, H - uy1, ux1, H - uy0
	case 5:
		return uy0, ux0, uy1, ux1
	case 6:
		return uy0, H - ux1, uy1, H - ux0
	case 7:
		return W - uy1, H - ux1, W - uy0, H - ux0
	case 8:
		return W - uy1, ux0, W - uy0, ux1
	default:
		return ux0, uy0, ux1, uy1
	}
}

// axisBounds precomputes source intervals for each destination index using
// exact integer floor division. Only valid for downscale / 1:1 (srcLen >= dstLen).
func axisBounds(srcLen, dstLen int) (lo, hi []int) {
	lo = make([]int, dstLen)
	hi = make([]int, dstLen)
	for i := 0; i < dstLen; i++ {
		a := i * srcLen / dstLen
		b := (i + 1) * srcLen / dstLen
		if b <= a {
			b = a + 1
		}
		if b > srcLen {
			b = srcLen
		}
		if a >= b {
			a = b - 1
		}
		lo[i], hi[i] = a, b
	}
	return
}

// ycbcrInfo caches geometry for a decoded YCbCr image.
type ycbcrInfo struct {
	y            *image.YCbCr
	w, h         int
	orient       int
	shX, shY     uint
	cw, ch       int
	ystride      int
	cstride      int
	ybase, cbase int
}

func newYCbCrInfo(y *image.YCbCr, orient int) *ycbcrInfo {
	b := y.Rect
	w, h := b.Dx(), b.Dy()
	var sx, sy uint
	switch y.SubsampleRatio {
	case image.YCbCrSubsampleRatio422:
		sx, sy = 1, 0
	case image.YCbCrSubsampleRatio420:
		sx, sy = 1, 1
	case image.YCbCrSubsampleRatio440:
		sx, sy = 0, 1
	case image.YCbCrSubsampleRatio411:
		sx, sy = 2, 0
	case image.YCbCrSubsampleRatio410:
		sx, sy = 2, 1
	}
	cw := (w + (1 << sx) - 1) >> sx
	ch := (h + (1 << sy) - 1) >> sy
	return &ycbcrInfo{
		y: y, w: w, h: h, orient: orient, shX: sx, shY: sy,
		cw: cw, ch: ch,
		ystride: y.YStride, cstride: y.CStride,
		ybase: y.YOffset(b.Min.X, b.Min.Y),
		cbase: y.COffset(b.Min.X, b.Min.Y),
	}
}

func (s *ycbcrInfo) yAt(sx, sy int) uint8 {
	return s.y.Y[s.ybase+sy*s.ystride+sx]
}

func (s *ycbcrInfo) chromaAt(cx, cy int) (uint8, uint8) {
	if cx < 0 {
		cx = 0
	} else if cx >= s.cw {
		cx = s.cw - 1
	}
	if cy < 0 {
		cy = 0
	} else if cy >= s.ch {
		cy = s.ch - 1
	}
	off := s.cbase + cy*s.cstride + cx
	return s.y.Cb[off], s.y.Cr[off]
}

// resampleYCbCr resamples a YCbCr source directly in the Y/Cb/Cr planes — no
// RGBA intermediate is ever allocated, keeping peak memory at ~1.5 bytes per
// source pixel plus the (small) destination. Orientation is applied during
// sampling so the output is always upright and ready for re-encoding.
func resampleYCbCr(src *image.YCbCr, orient, dstW, dstH int) *image.YCbCr {
	s := newYCbCrInfo(src, orient)
	uw, uh := uprightDims(s.w, s.h, orient)
	if dstW <= uw && dstH <= uh {
		return resampleYCbCrArea(s, uw, uh, dstW, dstH)
	}
	return resampleYCbCrBilinear(s, uw, uh, dstW, dstH)
}

func resampleYCbCrArea(s *ycbcrInfo, uw, uh, dstW, dstH int) *image.YCbCr {
	dst := image.NewYCbCr(image.Rect(0, 0, dstW, dstH), image.YCbCrSubsampleRatio420)
	uxLo, uxHi := axisBounds(uw, dstW)
	uyLo, uyHi := axisBounds(uh, dstH)
	orient, W, H := s.orient, s.w, s.h

	// Luma: area average over the mapped stored rectangle.
	for dy := 0; dy < dstH; dy++ {
		uy0, uy1 := uyLo[dy], uyHi[dy]
		row := dst.Y[dy*dst.YStride : dy*dst.YStride+dstW]
		for dx := 0; dx < dstW; dx++ {
			sx0, sy0, sx1, sy1 := orientRect(orient, W, H, uxLo[dx], uy0, uxHi[dx], uy1)
			var sum uint32
			for sy := sy0; sy < sy1; sy++ {
				off := s.ybase + sy*s.ystride + sx0
				for sx := sx0; sx < sx1; sx++ {
					sum += uint32(s.y.Y[off])
					off++
				}
			}
			n := uint32((sx1 - sx0) * (sy1 - sy0))
			row[dx] = uint8((sum + n/2) / n)
		}
	}

	// Chroma: each 4:2:0 destination chroma sample averages the mapped source
	// chroma rectangle covering its 2×2 destination block.
	dcw, dch := (dstW+1)/2, (dstH+1)/2
	for cy := 0; cy < dch; cy++ {
		dy0 := cy * 2
		dy1 := dy0 + 2
		if dy1 > dstH {
			dy1 = dstH
		}
		uy0, uy1 := uyLo[dy0], uyHi[dy1-1]
		for cx := 0; cx < dcw; cx++ {
			dx0 := cx * 2
			dx1 := dx0 + 2
			if dx1 > dstW {
				dx1 = dstW
			}
			ux0, ux1 := uxLo[dx0], uxHi[dx1-1]
			sx0, sy0, sx1, sy1 := orientRect(orient, W, H, ux0, uy0, ux1, uy1)
			cx0 := sx0 >> s.shX
			cx1 := (sx1 + (1 << s.shX) - 1) >> s.shX
			cy0 := sy0 >> s.shY
			cy1 := (sy1 + (1 << s.shY) - 1) >> s.shY
			if cx1 > s.cw {
				cx1 = s.cw
			}
			if cy1 > s.ch {
				cy1 = s.ch
			}
			if cx0 >= cx1 {
				cx0 = cx1 - 1
			}
			if cy0 >= cy1 {
				cy0 = cy1 - 1
			}
			var sumCb, sumCr, n int
			for yy := cy0; yy < cy1; yy++ {
				off := s.cbase + yy*s.cstride + cx0
				for xx := cx0; xx < cx1; xx++ {
					sumCb += int(s.y.Cb[off])
					sumCr += int(s.y.Cr[off])
					off++
					n++
				}
			}
			if n == 0 {
				n = 1
			}
			doff := cy*dst.CStride + cx
			dst.Cb[doff] = uint8((sumCb + n/2) / n)
			dst.Cr[doff] = uint8((sumCr + n/2) / n)
		}
	}
	return dst
}

func resampleYCbCrBilinear(s *ycbcrInfo, uw, uh, dstW, dstH int) *image.YCbCr {
	dst := image.NewYCbCr(image.Rect(0, 0, dstW, dstH), image.YCbCrSubsampleRatio420)
	orient, W, H := s.orient, s.w, s.h

	// Luma bilinear.
	for dy := 0; dy < dstH; dy++ {
		fy := (float64(dy)+0.5)*float64(uh)/float64(dstH) - 0.5
		if fy < 0 {
			fy = 0
		}
		if fy > float64(uh-1) {
			fy = float64(uh - 1)
		}
		y0 := int(math.Floor(fy))
		y1 := y0 + 1
		if y1 >= uh {
			y1 = uh - 1
		}
		wy := fy - float64(y0)
		row := dst.Y[dy*dst.YStride : dy*dst.YStride+dstW]
		for dx := 0; dx < dstW; dx++ {
			fx := (float64(dx)+0.5)*float64(uw)/float64(dstW) - 0.5
			if fx < 0 {
				fx = 0
			}
			if fx > float64(uw-1) {
				fx = float64(uw - 1)
			}
			x0 := int(math.Floor(fx))
			x1 := x0 + 1
			if x1 >= uw {
				x1 = uw - 1
			}
			wx := fx - float64(x0)
			sx00, sy00 := orientMap(orient, W, H, x0, y0)
			sx10, sy10 := orientMap(orient, W, H, x1, y0)
			sx01, sy01 := orientMap(orient, W, H, x0, y1)
			sx11, sy11 := orientMap(orient, W, H, x1, y1)
			v00 := float64(s.yAt(sx00, sy00))
			v10 := float64(s.yAt(sx10, sy10))
			v01 := float64(s.yAt(sx01, sy01))
			v11 := float64(s.yAt(sx11, sy11))
			top := v00*(1-wx) + v10*wx
			bot := v01*(1-wx) + v11*wx
			row[dx] = uint8(top*(1-wy) + bot*wy + 0.5)
		}
	}

	// Chroma bilinear in stored chroma space.
	dcw, dch := (dstW+1)/2, (dstH+1)/2
	for cy := 0; cy < dch; cy++ {
		fuy := (float64(cy*2)+1.0)*float64(uh)/float64(dstH) - 0.5
		if fuy < 0 {
			fuy = 0
		}
		if fuy > float64(uh-1) {
			fuy = float64(uh - 1)
		}
		for cx := 0; cx < dcw; cx++ {
			fux := (float64(cx*2)+1.0)*float64(uw)/float64(dstW) - 0.5
			if fux < 0 {
				fux = 0
			}
			if fux > float64(uw-1) {
				fux = float64(uw - 1)
			}
			fsx, fsy := orientMapF(orient, W, H, fux, fuy)
			csx := fsx / float64(uint(1)<<s.shX)
			csy := fsy / float64(uint(1)<<s.shY)
			if csx > float64(s.cw-1) {
				csx = float64(s.cw - 1)
			}
			if csy > float64(s.ch-1) {
				csy = float64(s.ch - 1)
			}
			x0 := int(math.Floor(csx))
			x1 := x0 + 1
			if x1 >= s.cw {
				x1 = s.cw - 1
			}
			y0 := int(math.Floor(csy))
			y1 := y0 + 1
			if y1 >= s.ch {
				y1 = s.ch - 1
			}
			wx := csx - float64(x0)
			wy := csy - float64(y0)
			cb00, cr00 := s.chromaAt(x0, y0)
			cb10, cr10 := s.chromaAt(x1, y0)
			cb01, cr01 := s.chromaAt(x0, y1)
			cb11, cr11 := s.chromaAt(x1, y1)
			doff := cy*dst.CStride + cx
			dst.Cb[doff] = uint8((float64(cb00)*(1-wx)+float64(cb10)*wx)*(1-wy) + (float64(cb01)*(1-wx)+float64(cb11)*wx)*wy + 0.5)
			dst.Cr[doff] = uint8((float64(cr00)*(1-wx)+float64(cr10)*wx)*(1-wy) + (float64(cr01)*(1-wx)+float64(cr11)*wx)*wy + 0.5)
		}
	}
	return dst
}

// resampleGray resamples a grayscale image (single 1-byte plane) with EXIF
// orientation applied during sampling.
func resampleGray(src *image.Gray, orient, dstW, dstH int) *image.Gray {
	b := src.Rect
	W, H := b.Dx(), b.Dy()
	uw, uh := uprightDims(W, H, orient)
	dst := image.NewGray(image.Rect(0, 0, dstW, dstH))
	sbase := src.PixOffset(b.Min.X, b.Min.Y)

	if dstW <= uw && dstH <= uh {
		uxLo, uxHi := axisBounds(uw, dstW)
		uyLo, uyHi := axisBounds(uh, dstH)
		for dy := 0; dy < dstH; dy++ {
			uy0, uy1 := uyLo[dy], uyHi[dy]
			row := dst.Pix[dy*dst.Stride : dy*dst.Stride+dstW]
			for dx := 0; dx < dstW; dx++ {
				sx0, sy0, sx1, sy1 := orientRect(orient, W, H, uxLo[dx], uy0, uxHi[dx], uy1)
				var sum uint32
				for sy := sy0; sy < sy1; sy++ {
					off := sbase + sy*src.Stride + sx0
					for sx := sx0; sx < sx1; sx++ {
						sum += uint32(src.Pix[off])
						off++
					}
				}
				n := uint32((sx1 - sx0) * (sy1 - sy0))
				row[dx] = uint8((sum + n/2) / n)
			}
		}
		return dst
	}

	// Bilinear upscale.
	at := func(sx, sy int) float64 { return float64(src.Pix[sbase+sy*src.Stride+sx]) }
	for dy := 0; dy < dstH; dy++ {
		fy := (float64(dy)+0.5)*float64(uh)/float64(dstH) - 0.5
		if fy < 0 {
			fy = 0
		}
		if fy > float64(uh-1) {
			fy = float64(uh - 1)
		}
		y0 := int(math.Floor(fy))
		y1 := y0 + 1
		if y1 >= uh {
			y1 = uh - 1
		}
		wy := fy - float64(y0)
		row := dst.Pix[dy*dst.Stride : dy*dst.Stride+dstW]
		for dx := 0; dx < dstW; dx++ {
			fx := (float64(dx)+0.5)*float64(uw)/float64(dstW) - 0.5
			if fx < 0 {
				fx = 0
			}
			if fx > float64(uw-1) {
				fx = float64(uw - 1)
			}
			x0 := int(math.Floor(fx))
			x1 := x0 + 1
			if x1 >= uw {
				x1 = uw - 1
			}
			wx := fx - float64(x0)
			sx00, sy00 := orientMap(orient, W, H, x0, y0)
			sx10, sy10 := orientMap(orient, W, H, x1, y0)
			sx01, sy01 := orientMap(orient, W, H, x0, y1)
			sx11, sy11 := orientMap(orient, W, H, x1, y1)
			top := at(sx00, sy00)*(1-wx) + at(sx10, sy10)*wx
			bot := at(sx01, sy01)*(1-wx) + at(sx11, sy11)*wx
			row[dx] = uint8(top*(1-wy) + bot*wy + 0.5)
		}
	}
	return dst
}

// pix4 is a flat 4-byte-per-pixel view over *image.NRGBA or *image.RGBA.
type pix4 struct {
	pix    []byte
	stride int
	w, h   int
}

func newPix4(pix []byte, stride, w, h int) pix4 {
	return pix4{pix: pix, stride: stride, w: w, h: h}
}

func (p pix4) at(x, y int) (r, g, b, a uint8) {
	o := y*p.stride + x*4
	return p.pix[o], p.pix[o+1], p.pix[o+2], p.pix[o+3]
}

// resamplePix4Area writes the area-averaged, orientation-corrected image into
// dstPix/dstStride (a 4-byte-per-pixel buffer of size dstW×dstH).
func resamplePix4Area(p pix4, orient, dstW, dstH int, dstPix []byte, dstStride int) {
	W, H := p.w, p.h
	uw, uh := uprightDims(W, H, orient)
	uxLo, uxHi := axisBounds(uw, dstW)
	uyLo, uyHi := axisBounds(uh, dstH)
	for dy := 0; dy < dstH; dy++ {
		uy0, uy1 := uyLo[dy], uyHi[dy]
		for dx := 0; dx < dstW; dx++ {
			sx0, sy0, sx1, sy1 := orientRect(orient, W, H, uxLo[dx], uy0, uxHi[dx], uy1)
			var sr, sg, sb, sa uint32
			for sy := sy0; sy < sy1; sy++ {
				rowOff := sy * p.stride
				for sx := sx0; sx < sx1; sx++ {
					o := rowOff + sx*4
					sr += uint32(p.pix[o])
					sg += uint32(p.pix[o+1])
					sb += uint32(p.pix[o+2])
					sa += uint32(p.pix[o+3])
				}
			}
			n := uint32((sx1 - sx0) * (sy1 - sy0))
			o := dy*dstStride + dx*4
			dstPix[o] = uint8((sr + n/2) / n)
			dstPix[o+1] = uint8((sg + n/2) / n)
			dstPix[o+2] = uint8((sb + n/2) / n)
			dstPix[o+3] = uint8((sa + n/2) / n)
		}
	}
}

func resamplePix4Bilinear(p pix4, orient, dstW, dstH int, dstPix []byte, dstStride int) {
	W, H := p.w, p.h
	uw, uh := uprightDims(W, H, orient)
	for dy := 0; dy < dstH; dy++ {
		fy := (float64(dy)+0.5)*float64(uh)/float64(dstH) - 0.5
		if fy < 0 {
			fy = 0
		}
		if fy > float64(uh-1) {
			fy = float64(uh - 1)
		}
		y0 := int(math.Floor(fy))
		y1 := y0 + 1
		if y1 >= uh {
			y1 = uh - 1
		}
		wy := fy - float64(y0)
		for dx := 0; dx < dstW; dx++ {
			fx := (float64(dx)+0.5)*float64(uw)/float64(dstW) - 0.5
			if fx < 0 {
				fx = 0
			}
			if fx > float64(uw-1) {
				fx = float64(uw - 1)
			}
			x0 := int(math.Floor(fx))
			x1 := x0 + 1
			if x1 >= uw {
				x1 = uw - 1
			}
			wx := fx - float64(x0)
			sx00, sy00 := orientMap(orient, W, H, x0, y0)
			sx10, sy10 := orientMap(orient, W, H, x1, y0)
			sx01, sy01 := orientMap(orient, W, H, x0, y1)
			sx11, sy11 := orientMap(orient, W, H, x1, y1)
			r00, g00, b00, a00 := p.at(sx00, sy00)
			r10, g10, b10, a10 := p.at(sx10, sy10)
			r01, g01, b01, a01 := p.at(sx01, sy01)
			r11, g11, b11, a11 := p.at(sx11, sy11)
			blend := func(v00, v10, v01, v11 uint8) uint8 {
				top := float64(v00)*(1-wx) + float64(v10)*wx
				bot := float64(v01)*(1-wx) + float64(v11)*wx
				return uint8(top*(1-wy) + bot*wy + 0.5)
			}
			o := dy*dstStride + dx*4
			dstPix[o] = blend(r00, r10, r01, r11)
			dstPix[o+1] = blend(g00, g10, g01, g11)
			dstPix[o+2] = blend(b00, b10, b01, b11)
			dstPix[o+3] = blend(a00, a10, a01, a11)
		}
	}
}

func resampleNRGBA(src *image.NRGBA, orient, dstW, dstH int) *image.NRGBA {
	b := src.Rect
	p := newPix4(src.Pix, src.Stride, b.Dx(), b.Dy())
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	uw, uh := uprightDims(p.w, p.h, orient)
	if dstW <= uw && dstH <= uh {
		resamplePix4Area(p, orient, dstW, dstH, dst.Pix, dst.Stride)
	} else {
		resamplePix4Bilinear(p, orient, dstW, dstH, dst.Pix, dst.Stride)
	}
	return dst
}

func resampleRGBA(src *image.RGBA, orient, dstW, dstH int) *image.RGBA {
	b := src.Rect
	p := newPix4(src.Pix, src.Stride, b.Dx(), b.Dy())
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	uw, uh := uprightDims(p.w, p.h, orient)
	if dstW <= uw && dstH <= uh {
		resamplePix4Area(p, orient, dstW, dstH, dst.Pix, dst.Stride)
	} else {
		resamplePix4Bilinear(p, orient, dstW, dstH, dst.Pix, dst.Stride)
	}
	return dst
}

// resampleImage returns an upright dw×dh copy of src with the given EXIF
// orientation applied. The concrete type is preserved where possible
// (*image.YCbCr, *image.Gray, *image.NRGBA, *image.RGBA); other types are
// converted to NRGBA once (bounded by the pixel cap checked by Process).
func resampleImage(src image.Image, orient, dw, dh int) image.Image {
	switch s := src.(type) {
	case *image.YCbCr:
		return resampleYCbCr(s, orient, dw, dh)
	case *image.Gray:
		return resampleGray(s, orient, dw, dh)
	case *image.NRGBA:
		return resampleNRGBA(s, orient, dw, dh)
	case *image.RGBA:
		return resampleRGBA(s, orient, dw, dh)
	default:
		b := src.Bounds()
		n := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
		draw.Draw(n, n.Bounds(), src, b.Min, draw.Src)
		return resampleNRGBA(n, orient, dw, dh)
	}
}
