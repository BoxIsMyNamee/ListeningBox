package main

import (
	"image"
	"math"
)

func pinButtonRect(w, h int) (x, y, size int) {
	pad := maxInt(10, w/22)
	size = maxInt(22, w/10)
	return w - pad - size, pad, size
}

// RenderCanvas renders the square widget background into a top-down 32-bit BGRA buffer.
// Text is drawn on top of this buffer via Win32 GDI DrawTextW for crisp Unicode/ClearType rendering.
func RenderCanvas(buf []byte, w, h int, art image.Image, showOverlay bool, nowPlaying bool, hovering bool, locked bool, pulsePhase float64) {
	if w <= 0 || h <= 0 || len(buf) < w*h*4 {
		return
	}

	if art != nil {
		drawCoverArt(buf, w, h, art)
	} else {
		drawVinylPlaceholder(buf, w, h)
	}

	// Bottom gradient scrim for crisp text legibility.
	if showOverlay {
		scrimTop := int(float64(h) * 0.42)
		if scrimTop < 0 {
			scrimTop = 0
		}
		scrimH := float64(h - scrimTop)
		for y := scrimTop; y < h; y++ {
			t := float64(y-scrimTop) / scrimH
			// Smooth ease-in curve up to ~86% dark at the bottom
			alpha := t * t * 0.88
			if hovering {
				alpha = math.Min(0.92, alpha+0.04)
			}
			inv := 1.0 - alpha
			rowOff := y * w * 4
			for x := 0; x < w; x++ {
				i := rowOff + x*4
				// Blend toward deep charcoal (10, 10, 14)
				buf[i+0] = uint8(float64(buf[i+0])*inv + 14.0*alpha)
				buf[i+1] = uint8(float64(buf[i+1])*inv + 10.0*alpha)
				buf[i+2] = uint8(float64(buf[i+2])*inv + 10.0*alpha)
				buf[i+3] = 255
			}
		}
	}

	// Subtle top-left status badge — shown only on hover so album art stays clean
	if hovering {
		pad := maxInt(10, w/22)
		pillH := maxInt(18, w/13)
		pillW := pillH
		if nowPlaying {
			pillW = int(float64(pillH) * 2.2)
		}
		drawRoundedRectBGRA(buf, w, h, pad, pad, pillW, pillH, float64(pillH)/2.0, 14, 14, 18, 0.68)

		dotR := float64(pillH) * 0.24
		dotCX := float64(pad) + float64(pillH)*0.5
		dotCY := float64(pad) + float64(pillH)*0.5
		if nowPlaying {
			// Gentle breathing pulse
			glow := 0.5 + 0.5*math.Sin(pulsePhase)
			drawCircleBGRA(buf, w, h, dotCX, dotCY, dotR*(1.35+0.25*glow), 60, 230, 120, 0.28*glow)
			drawCircleBGRA(buf, w, h, dotCX, dotCY, dotR, 74, 222, 128, 1.0)
		} else {
			drawCircleBGRA(buf, w, h, dotCX, dotCY, dotR, 160, 160, 170, 0.85)
		}

		// Upper-right Pin / Lock toggle button
		px, py, psize := pinButtonRect(w, h)
		if locked {
			drawRoundedRectBGRA(buf, w, h, px, py, psize, psize, float64(psize)/2.0, 235, 116, 59, 0.90)
			drawPinIconBGRA(buf, w, h, float64(px)+float64(psize)*0.5, float64(py)+float64(psize)*0.5, float64(psize)*0.36, true, 255, 255, 255)
		} else {
			drawRoundedRectBGRA(buf, w, h, px, py, psize, psize, float64(psize)/2.0, 14, 14, 18, 0.68)
			drawPinIconBGRA(buf, w, h, float64(px)+float64(psize)*0.5, float64(py)+float64(psize)*0.5, float64(psize)*0.36, false, 225, 228, 236)
		}
	}

	// Subtle 1px inner border for separation on dark wallpapers
	borderAlpha := 0.14
	if hovering {
		borderAlpha = 0.26
	}
	for x := 0; x < w; x++ {
		blendPixelBGRA(buf, w, h, x, 0, 255, 255, 255, borderAlpha)
		blendPixelBGRA(buf, w, h, x, h-1, 255, 255, 255, borderAlpha)
	}
	for y := 1; y < h-1; y++ {
		blendPixelBGRA(buf, w, h, 0, y, 255, 255, 255, borderAlpha)
		blendPixelBGRA(buf, w, h, w-1, y, 255, 255, 255, borderAlpha)
	}
}

// drawImageAlphaBGRA downscales srcRGBA using area-averaging and alpha-blends it onto buf.
func drawImageAlphaBGRA(buf []byte, bw, bh, dstX, dstY, dstW, dstH int, src *image.RGBA) {
	if src == nil || dstW <= 0 || dstH <= 0 {
		return
	}
	sw := src.Bounds().Dx()
	sh := src.Bounds().Dy()
	scaleX := float64(sw) / float64(dstW)
	scaleY := float64(sh) / float64(dstH)

	for dy := 0; dy < dstH; dy++ {
		py := dstY + dy
		if py < 0 || py >= bh {
			continue
		}
		sy0 := int(math.Floor(float64(dy) * scaleY))
		sy1 := int(math.Ceil(float64(dy+1) * scaleY))
		if sy0 < 0 {
			sy0 = 0
		}
		if sy1 > sh {
			sy1 = sh
		}
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}

		for dx := 0; dx < dstW; dx++ {
			px := dstX + dx
			if px < 0 || px >= bw {
				continue
			}
			sx0 := int(math.Floor(float64(dx) * scaleX))
			sx1 := int(math.Ceil(float64(dx+1) * scaleX))
			if sx0 < 0 {
				sx0 = 0
			}
			if sx1 > sw {
				sx1 = sw
			}
			if sx1 <= sx0 {
				sx1 = sx0 + 1
			}

			var sumR, sumG, sumB, sumA float64
			var count float64
			for sy := sy0; sy < sy1; sy++ {
				rowOff := sy * src.Stride
				for sx := sx0; sx < sx1; sx++ {
					off := rowOff + sx*4
					a := float64(src.Pix[off+3]) / 255.0
					sumR += float64(src.Pix[off+0]) * a
					sumG += float64(src.Pix[off+1]) * a
					sumB += float64(src.Pix[off+2]) * a
					sumA += a
					count++
				}
			}
			if count == 0 || sumA <= 0.001 {
				continue
			}
			alpha := sumA / count
			r := clampByte(sumR / sumA)
			g := clampByte(sumG / sumA)
			b := clampByte(sumB / sumA)
			blendPixelBGRA(buf, bw, bh, px, py, r, g, b, alpha)
		}
	}
}

// drawPinIconBGRA draws a crisp anti-aliased pushpin glyph (upright when locked, tilted 35° when unlocked).
func drawPinIconBGRA(buf []byte, bw, bh int, cx, cy, r float64, locked bool, cr, cg, cb uint8) {
	angle := 0.62 // ~35 deg tilt when unlocked
	if locked {
		angle = 0.0 // upright when pinned/locked
	}
	cosA := math.Cos(angle)
	sinA := math.Sin(angle)

	// Transform local pin coordinates (lx, ly) into pixel coordinates
	toWorld := func(lx, ly float64) (float64, float64) {
		return cx + lx*cosA - ly*sinA, cy + lx*sinA + ly*cosA
	}

	// Draw thick anti-aliased line segment in local space
	drawSeg := func(x0, y0, x1, y1, halfThick float64) {
		wx0, wy0 := toWorld(x0, y0)
		wx1, wy1 := toWorld(x1, y1)
		minX := maxInt(0, int(math.Floor(math.Min(wx0, wx1)-halfThick-1)))
		maxX := minInt(bw-1, int(math.Ceil(math.Max(wx0, wx1)+halfThick+1)))
		minY := maxInt(0, int(math.Floor(math.Min(wy0, wy1)-halfThick-1)))
		maxY := minInt(bh-1, int(math.Ceil(math.Max(wy0, wy1)+halfThick+1)))
		dx := wx1 - wx0
		dy := wy1 - wy0
		lenSq := dx*dx + dy*dy
		for py := minY; py <= maxY; py++ {
			for px := minX; px <= maxX; px++ {
				fx := float64(px) + 0.5 - wx0
				fy := float64(py) + 0.5 - wy0
				t := 0.0
				if lenSq > 0 {
					t = clamp01((fx*dx + fy*dy) / lenSq)
				}
				d := math.Hypot(fx-t*dx, fy-t*dy) - halfThick
				if d < 0.8 {
					blendPixelBGRA(buf, bw, bh, px, py, cr, cg, cb, clamp01(0.8-d))
				}
			}
		}
	}

	// Pin top bar
	drawSeg(-r*0.52, -r*0.80, r*0.52, -r*0.80, r*0.18)
	// Pin body stem
	drawSeg(0, -r*0.75, 0, r*0.12, r*0.26)
	// Pin collar / base
	drawSeg(-r*0.66, r*0.14, r*0.66, r*0.14, r*0.18)
	// Pin needle
	drawSeg(0, r*0.18, 0, r*0.92, r*0.12)
}

// drawCoverArt scales src to fill (w, h) using center-crop + bilinear interpolation.
func drawCoverArt(buf []byte, w, h int, src image.Image) {
	b := src.Bounds()
	sw := b.Dx()
	sh := b.Dy()
	if sw <= 0 || sh <= 0 {
		drawVinylPlaceholder(buf, w, h)
		return
	}

	// Pre-extract RGBA pixels for fast sampling
	rgba := imageToRGBA(src)
	stride := rgba.Stride
	pix := rgba.Pix

	// Center-crop to square aspect matching (w, h)
	scaleX := float64(sw) / float64(w)
	scaleY := float64(sh) / float64(h)
	scale := math.Min(scaleX, scaleY)
	cropW := float64(w) * scale
	cropH := float64(h) * scale
	offX := (float64(sw) - cropW) * 0.5
	offY := (float64(sh) - cropH) * 0.5

	for y := 0; y < h; y++ {
		sy := offY + (float64(y)+0.5)*scale - 0.5
		if sy < 0 {
			sy = 0
		}
		if sy > float64(sh-1) {
			sy = float64(sh - 1)
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		fy := sy - float64(y0)
		iy := 1.0 - fy

		row0 := y0 * stride
		row1 := y1 * stride
		dstRow := y * w * 4

		for x := 0; x < w; x++ {
			sx := offX + (float64(x)+0.5)*scale - 0.5
			if sx < 0 {
				sx = 0
			}
			if sx > float64(sw-1) {
				sx = float64(sw - 1)
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			fx := sx - float64(x0)
			ix := 1.0 - fx

			p00 := row0 + x0*4
			p10 := row0 + x1*4
			p01 := row1 + x0*4
			p11 := row1 + x1*4

			w00 := ix * iy
			w10 := fx * iy
			w01 := ix * fy
			w11 := fx * fy

			r := float64(pix[p00+0])*w00 + float64(pix[p10+0])*w10 + float64(pix[p01+0])*w01 + float64(pix[p11+0])*w11
			g := float64(pix[p00+1])*w00 + float64(pix[p10+1])*w10 + float64(pix[p01+1])*w01 + float64(pix[p11+1])*w11
			bl := float64(pix[p00+2])*w00 + float64(pix[p10+2])*w10 + float64(pix[p01+2])*w01 + float64(pix[p11+2])*w11

			di := dstRow + x*4
			buf[di+0] = clampByte(bl)
			buf[di+1] = clampByte(g)
			buf[di+2] = clampByte(r)
			buf[di+3] = 255
		}
	}
}

func imageToRGBA(src image.Image) *image.RGBA {
	if r, ok := src.(*image.RGBA); ok && r.Bounds().Min == (image.Point{}) {
		return r
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, bl, a := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			off := y*dst.Stride + x*4
			dst.Pix[off+0] = uint8(r >> 8)
			dst.Pix[off+1] = uint8(g >> 8)
			dst.Pix[off+2] = uint8(bl >> 8)
			dst.Pix[off+3] = uint8(a >> 8)
		}
	}
	return dst
}

// drawVinylPlaceholder draws a sleek dark vinyl record when no album art is available.
func drawVinylPlaceholder(buf []byte, w, h int) {
	cx := float64(w) * 0.5
	cy := float64(h) * 0.44
	maxR := float64(minInt(w, h)) * 0.36

	for y := 0; y < h; y++ {
		ty := float64(y) / float64(h)
		rowOff := y * w * 4
		for x := 0; x < w; x++ {
			tx := float64(x) / float64(w)
			// Deep slate radial background
			bgR := 20.0 + 14.0*(1.0-ty) + 6.0*(1.0-tx)
			bgG := 20.0 + 12.0*(1.0-ty) + 5.0*(1.0-tx)
			bgB := 26.0 + 18.0*(1.0-ty) + 8.0*(1.0-tx)

			dx := float64(x) - cx
			dy := float64(y) - cy
			dist := math.Hypot(dx, dy)

			r, g, b := bgR, bgG, bgB
			if dist <= maxR+1.0 {
				edge := clamp01(maxR + 1.0 - dist)
				// Vinyl disc with subtle concentric grooves + diagonal sheen
				angle := math.Atan2(dy, dx)
				sheen := math.Pow(math.Max(0, math.Cos(angle*2.0-1.1)), 6.0) * 18.0
				groove := 0.5 + 0.5*math.Sin(dist*1.4)
				vr := 16.0 + groove*5.0 + sheen
				vg := 16.0 + groove*5.0 + sheen
				vb := 20.0 + groove*6.0 + sheen*1.1

				// Coral-red Last.fm-inspired center label
				labelR := maxR * 0.36
				if dist < labelR+0.8 {
					le := clamp01(labelR + 0.8 - dist)
					vr = vr*(1-le) + 213.0*le
					vg = vg*(1-le) + 16.0*le
					vb = vb*(1-le) + 7.0*le
				}
				// Spindle hole
				holeR := maxR * 0.08
				if dist < holeR+0.8 {
					he := clamp01(holeR + 0.8 - dist)
					vr = vr*(1-he) + 18.0*he
					vg = vg*(1-he) + 18.0*he
					vb = vb*(1-he) + 22.0*he
				}

				r = r*(1-edge) + vr*edge
				g = g*(1-edge) + vg*edge
				b = b*(1-edge) + vb*edge
			}

			i := rowOff + x*4
			buf[i+0] = clampByte(b)
			buf[i+1] = clampByte(g)
			buf[i+2] = clampByte(r)
			buf[i+3] = 255
		}
	}
}

// GenerateAppIconBGRA creates a 32x32 ARGB/BGRA icon for the system tray and dialog window.
func GenerateAppIconBGRA(size int) []byte {
	buf := make([]byte, size*size*4)
	cx := float64(size) * 0.5
	cy := float64(size) * 0.5
	rad := float64(size) * 0.44

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx := float64(x) + 0.5 - cx
			dy := float64(y) + 0.5 - cy
			dist := math.Hypot(dx, dy)
			i := (y*size + x) * 4

			if dist > rad+1.0 {
				continue
			}
			alpha := clamp01(rad + 1.0 - dist)
			// Vibrant Last.fm red disc with dark vinyl center + white inner ring
			r, g, b := 213.0, 16.0, 7.0
			if dist < rad*0.42 {
				r, g, b = 22.0, 22.0, 26.0
			} else if dist < rad*0.50 {
				r, g, b = 245.0, 245.0, 250.0
			}
			if dist < rad*0.14 {
				r, g, b = 245.0, 245.0, 250.0
			}

			buf[i+0] = clampByte(b)
			buf[i+1] = clampByte(g)
			buf[i+2] = clampByte(r)
			buf[i+3] = clampByte(alpha * 255.0)
		}
	}
	return buf
}

func drawRoundedRectBGRA(buf []byte, bw, bh, x, y, rw, rh int, radius float64, r, g, b uint8, alpha float64) {
	x0 := maxInt(0, x)
	y0 := maxInt(0, y)
	x1 := minInt(bw, x+rw)
	y1 := minInt(bh, y+rh)
	for py := y0; py < y1; py++ {
		for px := x0; px < x1; px++ {
			// Signed distance to rounded box
			lx := float64(px-x) + 0.5
			ly := float64(py-y) + 0.5
			qx := math.Max(0, math.Abs(lx-float64(rw)*0.5)-(float64(rw)*0.5-radius))
			qy := math.Max(0, math.Abs(ly-float64(rh)*0.5)-(float64(rh)*0.5-radius))
			d := math.Hypot(qx, qy) - radius
			if d < 0.8 {
				cov := clamp01(0.8 - d)
				blendPixelBGRA(buf, bw, bh, px, py, r, g, b, alpha*cov)
			}
		}
	}
}

func drawCircleBGRA(buf []byte, bw, bh int, cx, cy, radius float64, r, g, b uint8, alpha float64) {
	x0 := maxInt(0, int(math.Floor(cx-radius-1)))
	y0 := maxInt(0, int(math.Floor(cy-radius-1)))
	x1 := minInt(bw, int(math.Ceil(cx+radius+1)))
	y1 := minInt(bh, int(math.Ceil(cy+radius+1)))
	for py := y0; py < y1; py++ {
		for px := x0; px < x1; px++ {
			d := math.Hypot(float64(px)+0.5-cx, float64(py)+0.5-cy) - radius
			if d < 0.8 {
				cov := clamp01(0.8 - d)
				blendPixelBGRA(buf, bw, bh, px, py, r, g, b, alpha*cov)
			}
		}
	}
}

func blendPixelBGRA(buf []byte, w, h, x, y int, r, g, b uint8, alpha float64) {
	if x < 0 || y < 0 || x >= w || y >= h || alpha <= 0 {
		return
	}
	i := (y*w + x) * 4
	inv := 1.0 - alpha
	buf[i+0] = clampByte(float64(buf[i+0])*inv + float64(b)*alpha)
	buf[i+1] = clampByte(float64(buf[i+1])*inv + float64(g)*alpha)
	buf[i+2] = clampByte(float64(buf[i+2])*inv + float64(r)*alpha)
	buf[i+3] = 255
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

func clampByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v + 0.5)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
