package picture

import (
	"image"
	"image/color"
)

// scale makes src w×h by averaging the area of src each new pixel covers, which suits the
// large reductions of a preview. The pixels are 8-bit RGBA: premultiplied as image.RGBA's
// when opaque, else straight as image.NRGBA's (the same layout, see encode).
func scale(src image.Image, w, h int, opaque bool) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	read := rowReader(src)
	cols := spans(sw, w)
	rows := spans(sh, h)
	line := make([]float32, sw*4) // one row of src
	got := -1                     // which row line holds
	hor := make([]float32, w*4)   // that row made w wide
	acc := make([]float32, w*4)   // the new row being summed
	for y, row := range rows {
		clear(acc)
		for _, c := range row {
			if c.at != got {
				read(b.Min.Y+c.at, b.Min.X, line)
				reduce(line, cols, hor)
				got = c.at
			}
			for i, v := range hor {
				acc[i] += v * c.w
			}
		}
		put(dst.Pix[y*dst.Stride:y*dst.Stride+w*4], acc, opaque)
	}
	return dst
}

// part is a share of one source pixel in a new one.
type part struct {
	at int
	w  float32
}

// spans gives, for each of the n new pixels along a side of src source pixels, the source
// pixels it covers and their shares, which add up to 1.
func spans(src, n int) [][]part {
	out := make([][]part, n)
	f := float64(src) / float64(n)
	for i := range n {
		lo, hi := float64(i)*f, float64(i+1)*f
		for at := int(lo); at < src && float64(at) < hi; at++ {
			w := min(hi, float64(at+1)) - max(lo, float64(at))
			if w > 0 {
				out[i] = append(out[i], part{at, float32(w / f)})
			}
		}
	}
	return out
}

func reduce(line []float32, cols [][]part, out []float32) {
	for x, col := range cols {
		var r, g, b, a float32
		for _, c := range col {
			p := line[c.at*4 : c.at*4+4 : c.at*4+4]
			r += p[0] * c.w
			g += p[1] * c.w
			b += p[2] * c.w
			a += p[3] * c.w
		}
		o := out[x*4 : x*4+4 : x*4+4]
		o[0], o[1], o[2], o[3] = r, g, b, a
	}
}

// put writes a summed row of premultiplied values as 8-bit pixels.
func put(pix []uint8, acc []float32, opaque bool) {
	for i := 0; i+3 < len(acc); i += 4 {
		r, g, b, a := acc[i], acc[i+1], acc[i+2], acc[i+3]
		if !opaque {
			if a < 0.5 {
				pix[i], pix[i+1], pix[i+2], pix[i+3] = 0, 0, 0, 0
				continue
			}
			k := 255 / a
			r, g, b = r*k, g*k, b*k
		} else {
			a = 255
		}
		pix[i], pix[i+1], pix[i+2], pix[i+3] = byte8(r), byte8(g), byte8(b), byte8(a)
	}
}

func byte8(v float32) uint8 {
	switch {
	case v <= 0:
		return 0
	case v >= 255:
		return 255
	}
	return uint8(v + 0.5)
}

// rowReader gives a function that fills line with row y of m from x0 on, as premultiplied
// RGBA from 0 to 255. The image types the decoders give are read directly; any other
// through At.
func rowReader(m image.Image) func(y, x0 int, line []float32) {
	n := m.Bounds().Dx()
	switch m := m.(type) {
	case *image.YCbCr:
		return func(y, x0 int, line []float32) {
			for x := range n {
				yi, ci := m.YOffset(x0+x, y), m.COffset(x0+x, y)
				r, g, b := color.YCbCrToRGB(m.Y[yi], m.Cb[ci], m.Cr[ci])
				set(line, x, float32(r), float32(g), float32(b), 255)
			}
		}
	case *image.RGBA:
		return func(y, x0 int, line []float32) {
			p := m.Pix[m.PixOffset(x0, y):]
			for x := range n {
				set(line, x, float32(p[x*4]), float32(p[x*4+1]), float32(p[x*4+2]), float32(p[x*4+3]))
			}
		}
	case *image.NRGBA:
		return func(y, x0 int, line []float32) {
			p := m.Pix[m.PixOffset(x0, y):]
			for x := range n {
				a := float32(p[x*4+3]) / 255
				set(line, x, float32(p[x*4])*a, float32(p[x*4+1])*a, float32(p[x*4+2])*a, a*255)
			}
		}
	case *image.Gray:
		return func(y, x0 int, line []float32) {
			p := m.Pix[m.PixOffset(x0, y):]
			for x := range n {
				v := float32(p[x])
				set(line, x, v, v, v, 255)
			}
		}
	case *image.NRGBA64:
		return func(y, x0 int, line []float32) {
			p := m.Pix[m.PixOffset(x0, y):]
			for x := range n {
				q := p[x*8 : x*8+8 : x*8+8]
				a := float32(uint16(q[6])<<8|uint16(q[7])) / 65535
				set(line, x, float32(uint16(q[0])<<8|uint16(q[1]))/257*a, float32(uint16(q[2])<<8|uint16(q[3]))/257*a,
					float32(uint16(q[4])<<8|uint16(q[5]))/257*a, a*255)
			}
		}
	case *image.RGBA64:
		return func(y, x0 int, line []float32) {
			p := m.Pix[m.PixOffset(x0, y):]
			for x := range n {
				q := p[x*8 : x*8+8 : x*8+8]
				set(line, x, float32(uint16(q[0])<<8|uint16(q[1]))/257, float32(uint16(q[2])<<8|uint16(q[3]))/257,
					float32(uint16(q[4])<<8|uint16(q[5]))/257, float32(uint16(q[6])<<8|uint16(q[7]))/257)
			}
		}
	case *image.Gray16:
		return func(y, x0 int, line []float32) {
			p := m.Pix[m.PixOffset(x0, y):]
			for x := range n {
				v := float32(uint16(p[x*2])<<8|uint16(p[x*2+1])) / 257
				set(line, x, v, v, v, 255)
			}
		}
	case *image.CMYK:
		return func(y, x0 int, line []float32) {
			p := m.Pix[m.PixOffset(x0, y):]
			for x := range n {
				r, g, b := color.CMYKToRGB(p[x*4], p[x*4+1], p[x*4+2], p[x*4+3])
				set(line, x, float32(r), float32(g), float32(b), 255)
			}
		}
	case *image.Paletted:
		var pal [256][4]float32
		for i, c := range m.Palette {
			r, g, b, a := c.RGBA()
			pal[i] = [4]float32{float32(r) / 257, float32(g) / 257, float32(b) / 257, float32(a) / 257}
		}
		return func(y, x0 int, line []float32) {
			p := m.Pix[m.PixOffset(x0, y):]
			for x := range n {
				c := &pal[p[x]]
				set(line, x, c[0], c[1], c[2], c[3])
			}
		}
	}
	return func(y, x0 int, line []float32) {
		for x := range n {
			r, g, b, a := m.At(x0+x, y).RGBA()
			set(line, x, float32(r)/257, float32(g)/257, float32(b)/257, float32(a)/257)
		}
	}
}

func set(line []float32, x int, r, g, b, a float32) {
	p := line[x*4 : x*4+4 : x*4+4]
	p[0], p[1], p[2], p[3] = r, g, b, a
}

// orient turns m upright by the EXIF orientation o (1 to 8; any other is 1).
func orient(m *image.RGBA, o int) *image.RGBA {
	if o < 2 || o > 8 {
		return m
	}
	w, h := m.Rect.Dx(), m.Rect.Dy()
	ow, oh := w, h
	if o >= 5 {
		ow, oh = h, w
	}
	out := image.NewRGBA(image.Rect(0, 0, ow, oh))
	for y := range h {
		for x := range w {
			var nx, ny int
			switch o {
			case 2:
				nx, ny = w-1-x, y
			case 3:
				nx, ny = w-1-x, h-1-y
			case 4:
				nx, ny = x, h-1-y
			case 5:
				nx, ny = y, x
			case 6:
				nx, ny = h-1-y, x
			case 7:
				nx, ny = h-1-y, w-1-x
			case 8:
				nx, ny = y, w-1-x
			}
			copy(out.Pix[ny*out.Stride+nx*4:ny*out.Stride+nx*4+4], m.Pix[y*m.Stride+x*4:y*m.Stride+x*4+4])
		}
	}
	return out
}
